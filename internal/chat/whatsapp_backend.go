package chat

// The first WhatsApp Web backend: it keeps the linked device connected and
// turns the initial history sync plus new messages into sltty conversations.

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

var ErrWhatsAppSession = errors.New("no WhatsApp session; run `sltty login whatsapp`")

type WhatsApp struct {
	client *whatsmeow.Client
	store  interface{ Close() error }
	self   types.JID

	mu      sync.RWMutex
	convs   map[string]Conversation
	history map[string][]Message
	events  chan Event
}

func NewWhatsApp(ctx context.Context) (*WhatsApp, error) {
	store, err := openWhatsAppStore(ctx)
	if err != nil {
		return nil, err
	}
	device, err := store.GetFirstDevice(ctx)
	if err != nil || device == nil || device.ID == nil {
		store.Close()
		return nil, ErrWhatsAppSession
	}
	w := &WhatsApp{store: store, self: *device.ID, convs: map[string]Conversation{}, history: map[string][]Message{}, events: make(chan Event, 1024)}
	w.client = whatsmeow.NewClient(device, nil)
	w.client.AddEventHandler(w.handle)
	if err := w.client.Connect(); err != nil {
		store.Close()
		return nil, err
	}
	if !w.client.WaitForConnection(30 * time.Second) {
		w.client.Disconnect()
		store.Close()
		return nil, errors.New("WhatsApp connection timed out")
	}
	// WhatsApp's history blob often has only a push name for a DM. Fetch the
	// authoritative contact and group names as well.
	go w.refreshNames(context.Background())
	return w, nil
}

func (w *WhatsApp) refreshNames(ctx context.Context) {
	names := map[string]string{}
	if groups, err := w.client.GetJoinedGroups(ctx); err == nil {
		for _, group := range groups {
			if group.Name != "" {
				names[group.JID.String()] = group.Name
			}
		}
	}
	if contacts, err := w.client.Store.Contacts.GetAllContacts(ctx); err == nil {
		for jid, contact := range contacts {
			name := contact.BusinessName
			if name == "" {
				name = contact.FullName
			}
			if name == "" {
				name = contact.FirstName
			}
			if name == "" {
				name = contact.PushName
			}
			if name != "" {
				names[jid.String()] = name
			}
		}
	}
	for id, name := range names {
		w.mu.Lock()
		conv, ok := w.convs[id]
		if ok && conv.Name != name {
			conv.Name = name
			w.convs[id] = conv
		}
		w.mu.Unlock()
		if ok && conv.Name == name {
			w.events <- Event{Kind: EvConv, ConvID: id, Conv: &conv}
		}
	}
}

func (w *WhatsApp) Close()               { w.client.Disconnect(); _ = w.store.Close() }
func (w *WhatsApp) Me() string           { return w.self.User }
func (w *WhatsApp) Workspace() string    { return "WhatsApp" }
func (w *WhatsApp) NoThreadsView()       {}
func (w *WhatsApp) Events() <-chan Event { return w.events }

func (w *WhatsApp) Conversations(context.Context) ([]Conversation, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := make([]Conversation, 0, len(w.convs))
	for _, c := range w.convs {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
func (w *WhatsApp) History(_ context.Context, id string) ([]Message, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return append([]Message(nil), w.history[id]...), nil
}
func (w *WhatsApp) Replies(context.Context, string, string) ([]Message, error) {
	return nil, errors.New("WhatsApp has no threads")
}
func (w *WhatsApp) Threads(context.Context) ([]ThreadSummary, error) { return nil, nil }
func (w *WhatsApp) Activity(context.Context) ([]Activity, error)     { return nil, nil }
func (w *WhatsApp) Search(_ context.Context, query string) ([]Hit, error) {
	q := ParseQuery(query)
	w.mu.RLock()
	defer w.mu.RUnlock()
	var out []Hit
	for id, msgs := range w.history {
		for _, m := range msgs {
			if allWords(m.Text, q.Words) {
				out = append(out, Hit{ConvID: id, Msg: m})
			}
		}
	}
	return out, nil
}
func allWords(s string, words []string) bool {
	for _, x := range words {
		if !containsFold(s, x) {
			return false
		}
	}
	return true
}
func containsFold(s, sub string) bool {
	return len(sub) == 0 || len(s) >= len(sub) && (stringContainsFold(s, sub))
}
func stringContainsFold(s, sub string) bool {
	for i := range s {
		if len(s)-i >= len(sub) && equalFold(s[i:i+len(sub)], sub) {
			return true
		}
	}
	return false
}
func equalFold(a, b string) bool { return strings.EqualFold(a, b) }

func (w *WhatsApp) Send(ctx context.Context, convID, _ string, text string) (Message, error) {
	jid, err := types.ParseJID(convID)
	if err != nil {
		return Message{}, err
	}
	resp, err := w.client.SendMessage(ctx, jid, &waE2E.Message{Conversation: proto.String(text)})
	if err != nil {
		return Message{}, err
	}
	m := Message{TS: resp.ID, User: w.Me(), UserID: w.self.String(), Text: text, At: time.Now()}
	w.incoming(jid, w.self, true, m.TS, m.At, w.Me(), text)
	return m, nil
}
func (w *WhatsApp) Edit(context.Context, string, string, string) (Message, error) {
	return Message{}, errors.New("WhatsApp editing is not implemented yet")
}
func (w *WhatsApp) React(context.Context, string, string, string) (Message, error) {
	return Message{}, errors.New("WhatsApp reactions are not implemented yet")
}
func (w *WhatsApp) Mark(context.Context, string, string) error { return nil }
func (w *WhatsApp) File(context.Context, string) ([]byte, error) {
	return nil, errors.New("WhatsApp files are not implemented yet")
}
func (w *WhatsApp) CustomEmoji(context.Context) ([]string, error) { return nil, nil }
func (w *WhatsApp) Presence(context.Context) (bool, error)        { return false, nil }
func (w *WhatsApp) SetPresence(context.Context, bool) error       { return nil }
func (w *WhatsApp) SetSnooze(context.Context, int) error          { return nil }

func (w *WhatsApp) handle(evt any) {
	switch e := evt.(type) {
	case *events.Message:
		w.incoming(e.Info.Chat, e.Info.Sender, e.Info.IsFromMe, e.Info.ID, e.Info.Timestamp, e.Info.PushName, textOf(e.Message))
	case *events.HistorySync:
		if e.Data != nil {
			w.historySync(e)
		}
	}
}

func (w *WhatsApp) historySync(sync *events.HistorySync) {
	for _, source := range sync.Data.GetConversations() {
		jid, err := types.ParseJID(source.GetID())
		if err != nil || jid.IsEmpty() {
			continue
		}
		name := source.GetName()
		if name == "" {
			name = jid.User
		}
		for _, item := range source.GetMessages() {
			web := item.GetMessage()
			if web == nil || web.GetKey() == nil {
				continue
			}
			key := web.GetKey()
			sender := jid
			if key.GetParticipant() != "" {
				if parsed, err := types.ParseJID(key.GetParticipant()); err == nil {
					sender = parsed
				}
			}
			w.incoming(jid, sender, key.GetFromMe(), key.GetID(), time.Unix(int64(web.GetMessageTimestamp()), 0), name, textOf(web.GetMessage()))
		}
		// A sync can contain an empty conversation; it still belongs in the sidebar.
		w.mu.Lock()
		if _, exists := w.convs[jid.String()]; !exists {
			kind := DM
			if jid.Server == types.GroupServer {
				kind = Channel
			}
			c := Conversation{ID: jid.String(), Name: name, Kind: kind, Unread: int(source.GetUnreadCount())}
			w.convs[c.ID] = c
			w.mu.Unlock()
			w.events <- Event{Kind: EvConv, ConvID: c.ID, Conv: &c}
		} else {
			w.mu.Unlock()
		}
	}
	go w.refreshNames(context.Background())
}
func textOf(m *waE2E.Message) string {
	if m == nil {
		return ""
	}
	if s := m.GetConversation(); s != "" {
		return s
	}
	if x := m.GetExtendedTextMessage(); x != nil {
		return x.GetText()
	}
	return "[media]"
}
func (w *WhatsApp) incoming(chat, sender types.JID, mine bool, id string, at time.Time, name, text string) {
	if chat.IsEmpty() || id == "" {
		return
	}
	conv := chat.String()
	if name == "" {
		name = chat.User
	}
	kind := DM
	if chat.Server == types.GroupServer {
		kind = Channel
	}
	m := Message{TS: id, User: name, UserID: sender.String(), Text: text, At: at}
	if mine {
		m.User = w.Me()
		m.UserID = w.self.String()
	}
	w.mu.Lock()
	c, exists := w.convs[conv]
	if !exists {
		c = Conversation{ID: conv, Name: name, Kind: kind}
		w.convs[conv] = c
	}
	w.history[conv] = append(w.history[conv], m)
	w.mu.Unlock()
	if !exists {
		w.events <- Event{Kind: EvConv, Conv: &c, ConvID: conv}
	}
	w.events <- Event{Kind: EvMessage, ConvID: conv, Conv: &c, Msg: m}
}
