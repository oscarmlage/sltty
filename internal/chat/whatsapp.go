package chat

// WhatsApp pairing and session storage use WhatsApp Web's multi-device
// protocol through whatsmeow. This is not an official WhatsApp client API.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types/events"
	_ "modernc.org/sqlite" // sqlstore needs a pure-Go SQLite driver.
)

// WhatsAppSessionPath holds the linked-device keys. It is as sensitive as a
// password and is kept in sltty's owner-only configuration directory.
func WhatsAppSessionPath() string { return filepath.Join(userConfigBase(), "sltty", "whatsapp.db") }

func openWhatsAppStore(ctx context.Context) (*sqlstore.Container, error) {
	path := WhatsAppSessionPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Create the file private before SQLite does (it would use the umask), and
	// tighten one an earlier version left loose.
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		f.Close()
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	return sqlstore.New(ctx, "sqlite", "file:"+path+"?_foreign_keys=on", nil)
}

// HasWhatsAppSession reports whether the local linked device has completed
// pairing. A database left by a cancelled QR login does not count.
func HasWhatsAppSession() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5e9)
	defer cancel()
	store, err := openWhatsAppStore(ctx)
	if err != nil {
		return false
	}
	defer store.Close()
	device, err := store.GetFirstDevice(ctx)
	return err == nil && device != nil && device.ID != nil
}

// WhatsAppLogout removes the linked-device credentials and the local message
// cache from this machine. It does not log the phone out of WhatsApp or remove
// other linked devices.
func WhatsAppLogout() error {
	for _, base := range []string{WhatsAppSessionPath(), WhatsAppCachePath()} {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			if err := os.Remove(base + suffix); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

// WhatsAppLogin links this computer by showing a WhatsApp Web QR code. In
// WhatsApp on the phone, open Settings → Linked devices → Link a device.
func WhatsAppLogin(ctx context.Context, out io.Writer) (string, error) {
	store, err := openWhatsAppStore(ctx)
	if err != nil {
		return "", err
	}
	defer store.Close()
	device, err := store.GetFirstDevice(ctx)
	if err != nil {
		return "", err
	}
	if device == nil {
		device = store.NewDevice()
	}
	client := whatsmeow.NewClient(device, nil)
	defer client.Disconnect()
	// WhatsApp sends the recent history once, right after pairing, and never
	// again: this process must keep it, or sltty would open with no chats.
	var keep atomic.Pointer[WhatsApp]
	var lastSync atomic.Int64
	connected := make(chan struct{}, 1)
	client.AddEventHandler(func(evt any) {
		switch e := evt.(type) {
		case *events.Connected:
			select {
			case connected <- struct{}{}:
			default:
			}
		case *events.HistorySync:
			if w := keep.Load(); w != nil && e.Data != nil {
				w.historySync(context.Background(), e)
				lastSync.Store(time.Now().UnixNano())
			}
		}
	})
	if client.Store.ID != nil {
		return client.Store.ID.User, nil
	}
	qr, err := client.GetQRChannel(ctx)
	if err != nil {
		return "", err
	}
	if err := client.Connect(); err != nil {
		return "", err
	}
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case item, ok := <-qr:
			if !ok {
				return "", errors.New("WhatsApp pairing ended without success")
			}
			switch item.Event {
			case whatsmeow.QRChannelEventCode:
				if err := showWhatsAppQR(out, item.Code); err != nil {
					return "", err
				}
			case "success":
				if client.Store.ID == nil {
					return "", errors.New("WhatsApp paired without an account ID")
				}
				// WhatsApp drops the connection right after pairing and the
				// client logs in again; leaving before that finishes can leave
				// the new device half registered.
				cache, err := openWaCache(WhatsAppCachePath())
				if err != nil {
					return "", err
				}
				w := newWhatsApp(cache, *client.Store.ID)
				defer w.Close()
				go func() { // nobody reads the events here
					for {
						select {
						case <-w.events:
						case <-w.done:
							return
						}
					}
				}()
				keep.Store(w)
				fmt.Fprintln(out, "\nLinked. Waiting for WhatsApp to send your chats (up to a minute)…")
				waitForHistory(ctx, connected, &lastSync)
				return client.Store.ID.User, nil
			case whatsmeow.QRChannelEventError:
				return "", item.Error
			default:
				return "", fmt.Errorf("WhatsApp pairing: %s", item.Event)
			}
		}
	}
}

func showWhatsAppQR(out io.Writer, code string) error {
	fmt.Fprint(out, "\nScan this with WhatsApp: Settings → Linked devices → Link a device\n\n")
	return showQR(out, code)
}

// waitForHistory returns once the connection is up and the history has
// stopped arriving (or after a minute at most).
func waitForHistory(ctx context.Context, connected <-chan struct{}, lastSync *atomic.Int64) {
	deadline := time.After(time.Minute)
	select {
	case <-connected:
	case <-deadline:
		return
	case <-ctx.Done():
		return
	}
	start := time.Now()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-deadline:
			return
		case <-ctx.Done():
			return
		case <-tick.C:
			last := lastSync.Load()
			switch {
			case last == 0 && time.Since(start) > 20*time.Second: // nothing is coming
				return
			case last != 0 && time.Since(time.Unix(0, last)) > 8*time.Second: // it went quiet
				return
			}
		}
	}
}
