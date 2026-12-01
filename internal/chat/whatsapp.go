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

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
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
	if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, err
		}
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

// WhatsAppLogout removes the linked-device credentials from this machine. It
// does not log the phone out of WhatsApp or remove other linked devices.
func WhatsAppLogout() error {
	if err := os.Remove(WhatsAppSessionPath()); err != nil && !os.IsNotExist(err) {
		return err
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
