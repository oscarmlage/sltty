package chat

// The WhatsApp Web backend: it keeps the linked device connected, stores what
// WhatsApp delivers (the initial history sync and live messages) in a local
// cache, and presents it as sltty conversations.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oscarmlage/sltty/internal/diag"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

var ErrWhatsAppSession = errors.New("no WhatsApp session; run `sltty login whatsapp`")

// maxWhatsAppUpload is the largest file sltty sends.
const maxWhatsAppUpload = 64 << 20

// maxWhatsAppPreview is the largest picture fetched just to show a preview.
const maxWhatsAppPreview = 8 << 20

// maxWhatsAppAvatar bounds a profile-picture download from WhatsApp's CDN.
const maxWhatsAppAvatar = 2 << 20

type WhatsApp struct {
	client *whatsmeow.Client
	store  interface{ Close() error }
	cache  *waCache
	self   types.JID
	me     string // the account's own JID, without its device

	mu     sync.RWMutex
	names  map[string]string // JID -> contact or group name
	sent   map[string]string // conversation -> last name sent in an EvConv
	events chan Event
	done   chan struct{}
	once   sync.Once
	cause  atomic.Value // string: why WhatsApp ended the connection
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
	cache, err := openWaCache(WhatsAppCachePath())
	if err != nil {
		store.Close()
		return nil, err
	}
	w := newWhatsApp(cache, *device.ID)
	w.store = store
	w.client = whatsmeow.NewClient(device, nil)
	w.client.AddEventHandler(w.handle)
	if err := w.client.Connect(); err != nil {
		w.Close()
		return nil, err
	}
	if !w.client.WaitForConnection(30 * time.Second) {
		reason, _ := w.cause.Load().(string)
		w.Close()
		if reason != "" {
			return nil, fmt.Errorf("WhatsApp ended the connection: %s", reason)
		}
		return nil, errors.New("WhatsApp connection timed out")
	}
	// Groups come from the server, so the first chat list already has them.
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	w.mu.Lock()
	for id, name := range w.seedGroups(sctx, false) {
		w.names[id] = name
	}
	w.mu.Unlock()
	cancel()
	go w.refreshNames(context.Background())
	return w, nil
}

// newWhatsApp builds a backend around a cache, without a connection.
func newWhatsApp(cache *waCache, self types.JID) *WhatsApp {
	return &WhatsApp{
		cache: cache, self: self, me: self.ToNonAD().String(),
		names: map[string]string{}, sent: map[string]string{},
		events: make(chan Event, 1024), done: make(chan struct{}),
	}
}

func (w *WhatsApp) Close() {
	w.once.Do(func() {
		close(w.done)
		if w.client != nil {
			w.client.Disconnect()
		}
		if w.store != nil {
			_ = w.store.Close()
		}
		if w.cache != nil {
			_ = w.cache.Close()
		}
	})
}

func (w *WhatsApp) Me() string           { return w.self.User }
func (w *WhatsApp) Workspace() string    { return "WhatsApp" }
func (w *WhatsApp) NoThreadsView()       {}
func (w *WhatsApp) Events() <-chan Event { return w.events }

// emit hands an event to the TUI. It never outlives Close.
func (w *WhatsApp) emit(e Event) {
	select {
	case w.events <- e:
	case <-w.done:
	}
}

// --- names ---------------------------------------------------------------

// canon gives a JID the form conversations are keyed by: no device, and a
// phone-number address where WhatsApp used a hidden (LID) one and we know it.
func (w *WhatsApp) canon(jid, alt types.JID) string {
	jid = jid.ToNonAD()
	if jid.Server != types.HiddenUserServer {
		return jid.String()
	}
	if alt = alt.ToNonAD(); alt.Server == types.DefaultUserServer {
		return alt.String()
	}
	if w.client != nil && w.client.Store != nil && w.client.Store.LIDs != nil {
		if pn, err := w.client.Store.LIDs.GetPNForLID(context.Background(), jid); err == nil && !pn.IsEmpty() {
			return pn.ToNonAD().String()
		}
	}
	return jid.String()
}

func userPart(jid string) string {
	u, _, _ := strings.Cut(jid, "@")
	u, _, _ = strings.Cut(u, ":")
	return u
}

// nameOf is how a person reads: their contact name, else the name they chose
// for themselves, else their number.
func (w *WhatsApp) nameOf(jid, push string) string {
	if jid == w.me {
		return w.Me()
	}
	// History can identify a group participant by its LID while Contacts has
	// their name under the mapped phone-number JID. Resolve it again here so
	// cached history benefits after the contact map arrives.
	resolved := jid
	if parsed, err := types.ParseJID(jid); err == nil {
		resolved = w.canon(parsed, types.EmptyJID)
	}
	w.mu.RLock()
	name := w.names[resolved]
	if name == "" {
		name = w.names[jid]
	}
	w.mu.RUnlock()
	switch {
	case name != "":
		return name
	case push != "":
		return push
	}
	return userPart(resolved)
}

func (w *WhatsApp) convName(c waConv) string {
	w.mu.RLock()
	name := w.names[c.ID]
	w.mu.RUnlock()
	switch {
	case name != "":
		return name
	case c.Name != "":
		return c.Name
	case c.Kind == Channel:
		return "Group"
	}
	return userPart(c.ID)
}

func (w *WhatsApp) conversation(c waConv) Conversation {
	out := Conversation{ID: c.ID, Name: w.convName(c), Kind: c.Kind, Unread: c.Unread, Muted: c.Muted, Pinned: c.Pinned, Section: "Chats"}
	if c.Kind == Channel { // a WhatsApp group
		out.Section, out.SectionEmoji = "Groups", "👥"
	}
	switch {
	case c.Archived:
		out.Section, out.SectionEmoji, out.Folded = "Archived", "🗄", true
	case c.Pinned:
		out.Section, out.SectionEmoji = "Pinned", "📌"
	}
	return out
}

// refreshNames loads the authoritative contact and group names; WhatsApp's
// history often has only the name a person chose for themselves.
func (w *WhatsApp) refreshNames(ctx context.Context) {
	if w.client == nil {
		return
	}
	names := w.seedGroups(ctx, true)
	if w.client.Store != nil && w.client.Store.Contacts != nil {
		if contacts, err := w.client.Store.Contacts.GetAllContacts(ctx); err == nil {
			for jid, c := range contacts {
				name := firstNonEmpty(c.FullName, c.BusinessName, c.FirstName, c.PushName)
				if name == "" {
					continue
				}
				names[jid.ToNonAD().String()] = name
				if jid.Server == types.HiddenUserServer {
					names[w.canon(jid, types.EmptyJID)] = name
				}
			}
		}
	}
	w.mu.Lock()
	for id, name := range names {
		w.names[id] = name
	}
	w.mu.Unlock()
	w.announceNames(ctx)
}

// seedGroups lists the groups the server says the user is in and makes sure
// each is a conversation, even when no history was kept (a session paired
// before the cache existed). It returns their names. With announce false no
// events are sent: used before the TUI starts reading them.
func (w *WhatsApp) seedGroups(ctx context.Context, announce bool) map[string]string {
	names := map[string]string{}
	groups, err := w.client.GetJoinedGroups(ctx)
	if err != nil {
		return names
	}
	for _, g := range groups {
		id := g.JID.String()
		if g.Name != "" {
			names[id] = g.Name
		}
		if _, ok := w.cache.conv(ctx, id); ok {
			continue
		}
		if w.cache.putConv(ctx, waConv{ID: id, Name: g.Name, Kind: Channel}) == nil && announce {
			c, _ := w.cache.conv(ctx, id)
			v := w.conversation(c)
			w.emit(Event{Kind: EvConv, ConvID: id, Conv: &v})
		}
	}
	return names
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

// announceNames tells the TUI about conversations whose name changed.
func (w *WhatsApp) announceNames(ctx context.Context) {
	convs, err := w.cache.convs(ctx)
	if err != nil {
		return
	}
	for _, c := range convs {
		v := w.conversation(c)
		w.mu.Lock()
		changed := w.sent[c.ID] != "" && w.sent[c.ID] != v.Name
		w.sent[c.ID] = v.Name
		w.mu.Unlock()
		if changed {
			w.emit(Event{Kind: EvConv, ConvID: c.ID, Conv: &v})
		}
	}
}

// --- reading -------------------------------------------------------------

var sectionRank = map[string]int{"Pinned": 0, "Chats": 1, "Groups": 2, "Archived": 3}

func (w *WhatsApp) Conversations(ctx context.Context) ([]Conversation, error) {
	convs, err := w.cache.convs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Conversation, 0, len(convs))
	for _, c := range convs {
		v := w.conversation(c)
		w.mu.Lock()
		w.sent[c.ID] = v.Name
		w.mu.Unlock()
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool { return sectionRank[out[i].Section] < sectionRank[out[j].Section] })
	return out, nil
}

func (w *WhatsApp) message(m waMsg) Message {
	out := Message{
		TS: m.ID, UserID: m.Sender, Text: m.Text, At: m.At, Edited: m.Edited,
		Files: m.Files, Reactions: w.reactions(m.Reacts),
	}
	out.User = w.nameOf(m.Sender, m.Push)
	if m.Mine {
		out.User, out.UserID = w.Me(), w.me
	}
	if m.QuoteText != "" || m.QuoteWho != "" {
		who := ""
		if m.QuoteWho != "" {
			who = w.nameOf(m.QuoteWho, "")
		}
		out.Quote = &Quote{Who: who, Text: m.QuoteText}
	}
	return out
}

func (w *WhatsApp) reactions(by map[string]string) []Reaction {
	if len(by) == 0 {
		return nil
	}
	byEmoji := map[string]*Reaction{}
	for jid, emoji := range by {
		r := byEmoji[emoji]
		if r == nil {
			r = &Reaction{Emoji: emoji}
			byEmoji[emoji] = r
		}
		r.Count++
		r.Mine = r.Mine || jid == w.me
		r.Users = append(r.Users, w.nameOf(jid, ""))
	}
	out := make([]Reaction, 0, len(byEmoji))
	for _, r := range byEmoji {
		sort.Strings(r.Users)
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Emoji < out[j].Emoji
	})
	return out
}

func (w *WhatsApp) History(ctx context.Context, id string) ([]Message, error) {
	msgs, err := w.cache.history(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		out[i] = w.message(m)
	}
	return out, nil
}

func (w *WhatsApp) Replies(context.Context, string, string) ([]Message, error) {
	return nil, errors.New("WhatsApp has no threads")
}
func (w *WhatsApp) Threads(context.Context) ([]ThreadSummary, error) { return nil, nil }
func (w *WhatsApp) Activity(context.Context) ([]Activity, error)     { return nil, nil }

func (w *WhatsApp) Search(ctx context.Context, query string) ([]Hit, error) {
	q := ParseQuery(query)
	msgs, err := w.cache.search(ctx, q.Words, 500)
	if err != nil {
		return nil, err
	}
	var out []Hit
	for _, m := range msgs {
		msg := w.message(m)
		if q.In != "" {
			if c, ok := w.cache.conv(ctx, m.Conv); !ok || !strings.Contains(strings.ToLower(w.convName(c)), q.In) {
				continue
			}
		}
		if q.From != "" && !strings.Contains(strings.ToLower(msg.User), q.From) {
			continue
		}
		out = append(out, Hit{ConvID: m.Conv, Msg: msg})
	}
	return out, nil
}

// --- writing -------------------------------------------------------------

func (w *WhatsApp) connected() error {
	if w.client == nil {
		return errors.New("WhatsApp is not connected")
	}
	return nil
}

func (w *WhatsApp) Send(ctx context.Context, convID, _ string, text string) (Message, error) {
	return w.sendText(ctx, convID, "", text)
}

// Reply answers a message of the conversation with a quote of it.
func (w *WhatsApp) Reply(ctx context.Context, convID, ts, text string) (Message, error) {
	return w.sendText(ctx, convID, ts, text)
}

func (w *WhatsApp) sendText(ctx context.Context, convID, replyTo, text string) (Message, error) {
	if err := w.connected(); err != nil {
		return Message{}, err
	}
	if strings.TrimSpace(text) == "" {
		return Message{}, errors.New("nothing to send")
	}
	jid, err := types.ParseJID(convID)
	if err != nil {
		return Message{}, err
	}
	msg := &waE2E.Message{Conversation: proto.String(text)}
	if ci := w.quoteContext(ctx, convID, replyTo); ci != nil {
		msg = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(text), ContextInfo: ci}}
	}
	return w.deliver(ctx, jid, msg, replyTo)
}

// quoteContext is the WhatsApp reply header for message ts, or nil.
func (w *WhatsApp) quoteContext(ctx context.Context, conv, ts string) *waE2E.ContextInfo {
	if ts == "" {
		return nil
	}
	q, ok := w.cache.msg(ctx, conv, ts)
	if !ok {
		return nil
	}
	sender := q.Sender
	if q.Mine {
		sender = w.me
	}
	return &waE2E.ContextInfo{
		StanzaID:      proto.String(q.ID),
		Participant:   proto.String(sender),
		QuotedMessage: &waE2E.Message{Conversation: proto.String(q.Text)},
	}
}

// deliver sends msg and records it as the user's own message.
func (w *WhatsApp) deliver(ctx context.Context, to types.JID, msg *waE2E.Message, replyTo string) (Message, error) {
	resp, err := w.client.SendMessage(ctx, to, msg)
	if err != nil {
		return Message{}, err
	}
	conv := to.ToNonAD().String()
	at := resp.Timestamp
	if at.IsZero() {
		at = time.Now()
	}
	content := waDescribe(conv, resp.ID, msg)
	m := waMsg{Conv: conv, ID: resp.ID, Sender: w.me, Mine: true, Text: content.Text, At: at, Files: content.Files, Read: true}
	if q, ok := w.cache.msg(ctx, conv, replyTo); ok && replyTo != "" {
		m.QuoteWho, m.QuoteText = q.Sender, firstLine(q.Text)
		if q.Mine {
			m.QuoteWho = w.me
		}
	}
	if content.Media {
		m.Raw, _ = proto.Marshal(msg)
	}
	out, _ := w.record(ctx, m, kindOf(to), "", false)
	return out, nil
}

func kindOf(jid types.JID) Kind {
	if jid.Server == types.GroupServer {
		return Channel
	}
	return DM
}

func (w *WhatsApp) Edit(ctx context.Context, convID, ts, text string) (Message, error) {
	if err := w.connected(); err != nil {
		return Message{}, err
	}
	m, ok := w.cache.msg(ctx, convID, ts)
	if !ok || !m.Mine {
		return Message{}, errors.New("only your own messages can be edited")
	}
	if strings.TrimSpace(text) == "" {
		return Message{}, errors.New("a message cannot be edited to nothing")
	}
	jid, err := types.ParseJID(convID)
	if err != nil {
		return Message{}, err
	}
	edit := w.client.BuildEdit(jid, ts, &waE2E.Message{Conversation: proto.String(text)})
	if _, err := w.client.SendMessage(ctx, jid, edit); err != nil {
		return Message{}, err
	}
	if err := w.cache.edit(ctx, convID, ts, text); err != nil {
		return Message{}, err
	}
	m.Text, m.Edited = text, true
	return w.message(m), nil
}

func (w *WhatsApp) React(ctx context.Context, convID, ts, emoji string) (Message, error) {
	if err := w.connected(); err != nil {
		return Message{}, err
	}
	m, ok := w.cache.msg(ctx, convID, ts)
	if !ok {
		return Message{}, errors.New("message not found")
	}
	jid, err := types.ParseJID(convID)
	if err != nil {
		return Message{}, err
	}
	sender, err := types.ParseJID(m.Sender)
	if err != nil {
		return Message{}, err
	}
	if m.Reacts == nil {
		m.Reacts = map[string]string{}
	}
	send := emoji
	if m.Reacts[w.me] == emoji { // the same emoji again takes it back
		send = ""
	}
	if _, err := w.client.SendMessage(ctx, jid, w.client.BuildReaction(jid, sender, ts, send)); err != nil {
		return Message{}, err
	}
	if send == "" {
		delete(m.Reacts, w.me)
	} else {
		m.Reacts[w.me] = send
	}
	if err := w.cache.setReacts(ctx, convID, ts, m.Reacts); err != nil {
		return Message{}, err
	}
	return w.message(m), nil
}

// Mark tells WhatsApp the conversation was read up to ts: the sender's ticks
// turn blue (unless read receipts are off) and the phone clears its badge.
func (w *WhatsApp) Mark(ctx context.Context, convID, ts string) error {
	at := time.Now()
	if m, ok := w.cache.msg(ctx, convID, ts); ok {
		at = m.At
	}
	pending, err := w.cache.unreadIncoming(ctx, convID, at)
	if err != nil {
		return err
	}
	if err := w.cache.markRead(ctx, convID, at); err != nil {
		return err
	}
	if err := w.cache.setUnread(ctx, convID, 0); err != nil {
		return err
	}
	if w.client == nil || len(pending) == 0 {
		return nil
	}
	chat, err := types.ParseJID(convID)
	if err != nil {
		return err
	}
	// One receipt per sender, as groups need.
	bySender := map[string][]types.MessageID{}
	var order []string
	for _, m := range pending {
		if _, seen := bySender[m.Sender]; !seen {
			order = append(order, m.Sender)
		}
		bySender[m.Sender] = append(bySender[m.Sender], m.ID)
	}
	for _, s := range order {
		sender, err := types.ParseJID(s)
		if err != nil {
			continue
		}
		ids := bySender[s]
		for len(ids) > 0 {
			n := min(len(ids), 100)
			if err := w.client.MarkRead(ctx, ids[:n], at, chat, sender); err != nil {
				return err
			}
			ids = ids[n:]
		}
	}
	return nil
}

// Typing shows "typing…" to the other side.
func (w *WhatsApp) Typing(ctx context.Context, convID, _ string) error {
	if w.client == nil {
		return nil
	}
	jid, err := types.ParseJID(convID)
	if err != nil {
		return err
	}
	return w.client.SendChatPresence(ctx, jid, types.ChatPresenceComposing, types.ChatPresenceMediaText)
}

// Upload sends a picture, video, audio file or document.
func (w *WhatsApp) Upload(ctx context.Context, convID, _ string, text string, f Upload) (Message, error) {
	if err := w.connected(); err != nil {
		return Message{}, err
	}
	if len(f.Data) == 0 {
		return Message{}, errors.New("empty file")
	}
	if len(f.Data) > maxWhatsAppUpload {
		return Message{}, fmt.Errorf("%s is too large: WhatsApp files are limited to %d MB here", f.Name, maxWhatsAppUpload>>20)
	}
	jid, err := types.ParseJID(convID)
	if err != nil {
		return Message{}, err
	}
	mime := http.DetectContentType(f.Data)
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = mime[:i]
	}
	kind := whatsmeow.MediaDocument
	switch {
	case strings.HasPrefix(mime, "image/") && mime != "image/svg+xml":
		kind = whatsmeow.MediaImage
	case strings.HasPrefix(mime, "video/"):
		kind = whatsmeow.MediaVideo
	case strings.HasPrefix(mime, "audio/"):
		kind = whatsmeow.MediaAudio
	}
	up, err := w.client.Upload(ctx, f.Data, kind)
	if err != nil {
		return Message{}, err
	}
	ci := w.quoteContext(ctx, convID, f.ReplyTo)
	var caption *string
	if text != "" {
		caption = proto.String(text)
	}
	msg := &waE2E.Message{}
	switch kind {
	case whatsmeow.MediaImage:
		msg.ImageMessage = &waE2E.ImageMessage{Caption: caption, Mimetype: &mime, URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, ContextInfo: ci}
	case whatsmeow.MediaVideo:
		msg.VideoMessage = &waE2E.VideoMessage{Caption: caption, Mimetype: &mime, URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, ContextInfo: ci}
	case whatsmeow.MediaAudio:
		msg.AudioMessage = &waE2E.AudioMessage{Mimetype: &mime, URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, ContextInfo: ci}
	default:
		msg.DocumentMessage = &waE2E.DocumentMessage{Caption: caption, Mimetype: &mime, FileName: proto.String(f.Name), URL: &up.URL, DirectPath: &up.DirectPath,
			MediaKey: up.MediaKey, FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, ContextInfo: ci}
	}
	return w.deliver(ctx, jid, msg, f.ReplyTo)
}

// File returns a picture for an attachment: the small preview WhatsApp sent
// along, or with "full:" the original, downloaded and decrypted.
func (w *WhatsApp) File(ctx context.Context, id string) ([]byte, error) {
	if who, ok := strings.CutPrefix(id, "avatar:"); ok {
		return w.avatar(ctx, who)
	}
	full := strings.HasPrefix(id, "full:")
	id = strings.TrimPrefix(id, "full:")
	conv, msgID, ok := splitWaFileID(id)
	if !ok {
		return nil, errors.New("WhatsApp has no such file")
	}
	m, ok := w.cache.msg(ctx, conv, msgID)
	if !ok || len(m.Raw) == 0 {
		return nil, errors.New("WhatsApp file is not available")
	}
	var raw waE2E.Message
	if err := proto.Unmarshal(m.Raw, &raw); err != nil {
		return nil, err
	}
	kind, thumb, size := waDownloadable(&raw)
	if !full && len(thumb) > 0 {
		return thumb, nil
	}
	// No preview came with the message (history syncs drop it): a picture is
	// small enough to fetch whole; anything else has nothing to show.
	if !full && (kind != "image" || size > maxWhatsAppPreview) {
		return nil, errors.New("no preview")
	}
	if err := w.connected(); err != nil {
		return nil, err
	}
	if size > maxWhatsAppUpload {
		return nil, fmt.Errorf("file is too large to open here (%d MB)", size>>20)
	}
	return w.client.DownloadAny(ctx, &raw)
}

// avatar fetches WhatsApp's small profile-picture variant on demand. WhatsApp
// may decline to share it according to the person's privacy settings.
func (w *WhatsApp) avatar(ctx context.Context, id string) ([]byte, error) {
	jid, err := types.ParseJID(id)
	if err != nil {
		return nil, fmt.Errorf("invalid WhatsApp avatar ID: %w", err)
	}
	if resolved, err := types.ParseJID(w.canon(jid, types.EmptyJID)); err == nil {
		jid = resolved
	}
	if err := w.connected(); err != nil {
		return nil, err
	}
	info, err := w.client.GetProfilePictureInfo(ctx, jid, &whatsmeow.GetProfilePictureParams{Preview: true})
	if err != nil {
		return nil, err
	}
	if info == nil || info.URL == "" {
		return nil, errors.New("WhatsApp has no profile picture")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.URL, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("WhatsApp avatar: HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxWhatsAppAvatar+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxWhatsAppAvatar {
		return nil, fmt.Errorf("WhatsApp avatar is too large (%d MB)", len(b)>>20)
	}
	return b, nil
}

func (w *WhatsApp) CustomEmoji(context.Context) ([]string, error) { return nil, nil }
func (w *WhatsApp) Presence(context.Context) (bool, error)        { return false, nil }
func (w *WhatsApp) SetPresence(context.Context, bool) error       { return nil }
func (w *WhatsApp) SetSnooze(context.Context, int) error          { return nil }

// --- events --------------------------------------------------------------

func (w *WhatsApp) handle(evt any) {
	ctx := context.Background()
	switch e := evt.(type) {
	case events.PermanentDisconnect:
		w.cause.Store(e.PermanentDisconnectDescription())
		diag.Printf("whatsapp: disconnected: %s", e.PermanentDisconnectDescription())
	case *events.Disconnected:
		diag.Printf("whatsapp: disconnected")
	case *events.Connected:
		diag.Printf("whatsapp: connected")
	case *events.Message:
		w.onMessage(ctx, e)
	case *events.HistorySync:
		if e.Data != nil {
			w.historySync(ctx, e)
		}
	case *events.DeleteForMe:
		chat := w.canon(e.ChatJID, types.EmptyJID)
		if ok, _ := w.cache.remove(ctx, chat, e.MessageID); ok {
			w.emit(Event{Kind: EvDeleted, ConvID: chat, TS: []string{e.MessageID}})
		}
	case *events.MarkChatAsRead:
		if e.Action != nil && e.Action.GetRead() {
			w.readElsewhere(ctx, w.canon(e.JID, types.EmptyJID))
		} else if e.Action != nil {
			chat := w.canon(e.JID, types.EmptyJID)
			if c, ok := w.cache.conv(ctx, chat); ok && c.Unread == 0 {
				_ = w.cache.setUnread(ctx, chat, 1)
				w.emit(Event{Kind: EvUnreadMark, ConvID: chat, Unread: 1})
			}
		}
	case *events.Receipt:
		if e.Type == types.ReceiptTypeReadSelf {
			w.readElsewhere(ctx, w.canon(e.Chat, types.EmptyJID))
		}
	case *events.ChatPresence:
		action := ""
		if e.State == types.ChatPresenceComposing {
			action = "typing"
			if e.Media == types.ChatPresenceMediaAudio {
				action = "recording a voice message"
			}
		}
		chat := w.canon(e.Chat, types.EmptyJID)
		w.emit(Event{Kind: EvTyping, ConvID: chat, User: w.nameOf(w.canon(e.Sender, e.SenderAlt), ""), Action: action})
	case *events.Mute:
		w.flag(ctx, e.JID, "muted", e.Action != nil && e.Action.GetMuted())
	case *events.Pin:
		w.flag(ctx, e.JID, "pinned", e.Action != nil && e.Action.GetPinned())
	case *events.Archive:
		w.flag(ctx, e.JID, "archived", e.Action != nil && e.Action.GetArchived())
	case *events.PushName, *events.Contact, *events.GroupInfo:
		go w.refreshNames(ctx)
	}
}

// readElsewhere clears a conversation's unread count: the phone read it.
func (w *WhatsApp) readElsewhere(ctx context.Context, chat string) {
	if _, ok := w.cache.conv(ctx, chat); !ok {
		return
	}
	_ = w.cache.markRead(ctx, chat, time.Now().Add(time.Hour))
	_ = w.cache.setUnread(ctx, chat, 0)
	w.emit(Event{Kind: EvRead, ConvID: chat, Unread: 0})
}

func (w *WhatsApp) flag(ctx context.Context, jid types.JID, col string, on bool) {
	chat := w.canon(jid, types.EmptyJID)
	if _, ok := w.cache.conv(ctx, chat); !ok {
		return
	}
	if err := w.cache.setConvFlag(ctx, chat, col, on); err != nil {
		return
	}
	if c, ok := w.cache.conv(ctx, chat); ok {
		v := w.conversation(c)
		w.emit(Event{Kind: EvConv, ConvID: chat, Conv: &v})
	}
}

// ignoredChat is a chat sltty does not show: status updates, broadcast lists
// and channels (newsletters).
func ignoredChat(j types.JID) bool {
	switch j.Server {
	case types.BroadcastServer, types.NewsletterServer:
		return true
	}
	return j.IsEmpty()
}

func (w *WhatsApp) chatOf(info types.MessageInfo) string {
	alt := info.SenderAlt
	if info.IsFromMe {
		alt = info.RecipientAlt
	}
	if info.IsGroup {
		alt = types.EmptyJID
	}
	return w.canon(info.Chat, alt)
}

func (w *WhatsApp) onMessage(ctx context.Context, e *events.Message) {
	if ignoredChat(e.Info.Chat) || e.Message == nil {
		return
	}
	chat := w.chatOf(e.Info)
	sender := w.canon(e.Info.Sender, e.Info.SenderAlt)
	if e.Info.IsFromMe {
		sender = w.me
	}
	if p := e.Message.GetProtocolMessage(); p != nil {
		w.protocol(ctx, chat, p)
		return
	}
	if r := e.Message.GetReactionMessage(); r != nil {
		w.reaction(ctx, chat, sender, r)
		return
	}
	push := e.Info.PushName
	if e.Info.IsFromMe {
		push = ""
	}
	m, ok := w.parse(chat, sender, e.Info.IsFromMe, e.Info.ID, push, e.Info.Timestamp, e.Message, true)
	if !ok {
		return
	}
	convName := ""
	if !e.Info.IsGroup && !e.Info.IsFromMe {
		convName = push
	}
	w.record(ctx, m, kindOf(e.Info.Chat), convName, true)
}

// parse turns a protobuf message into its stored form; ok is false for one
// with nothing to show.
func (w *WhatsApp) parse(chat, sender string, mine bool, id, push string, at time.Time, msg *waE2E.Message, live bool) (waMsg, bool) {
	c := waDescribe(chat, id, msg)
	if c.Text == "" && len(c.Files) == 0 {
		return waMsg{}, false
	}
	m := waMsg{Conv: chat, ID: id, Sender: sender, Push: push, Mine: mine, Text: c.Text, At: at, Files: c.Files, QuoteText: c.QuoteTxt, Read: !live || mine}
	if c.QuoteID != "" {
		m.QuoteWho = userKey(c.QuoteBy)
	}
	if c.Media {
		m.Raw, _ = proto.Marshal(msg)
	}
	return m, true
}

// userKey normalises a participant JID the way senders are stored.
func userKey(s string) string {
	if s == "" {
		return ""
	}
	j, err := types.ParseJID(s)
	if err != nil {
		return s
	}
	return j.ToNonAD().String()
}

// record stores a message and tells the TUI. A message already known is not
// repeated. live messages from others add to the unread count.
func (w *WhatsApp) record(ctx context.Context, m waMsg, kind Kind, convName string, live bool) (Message, bool) {
	_, existed := w.cache.conv(ctx, m.Conv)
	if err := w.cache.putConv(ctx, waConv{ID: m.Conv, Name: convName, Kind: kind, LastAt: m.At}); err != nil {
		return Message{}, false
	}
	fresh, err := w.cache.putMsg(ctx, m)
	if err != nil || !fresh {
		return Message{}, false
	}
	if live && !m.Mine {
		_ = w.cache.addUnread(ctx, m.Conv, 1)
	}
	c, _ := w.cache.conv(ctx, m.Conv)
	v := w.conversation(c)
	if !existed {
		w.emit(Event{Kind: EvConv, ConvID: m.Conv, Conv: &v})
	}
	out := w.message(m)
	w.emit(Event{Kind: EvMessage, ConvID: m.Conv, Conv: &v, Msg: out})
	return out, true
}

func (w *WhatsApp) protocol(ctx context.Context, chat string, p *waE2E.ProtocolMessage) {
	id := p.GetKey().GetID()
	if id == "" {
		return
	}
	switch p.GetType() {
	case waE2E.ProtocolMessage_REVOKE:
		if ok, _ := w.cache.remove(ctx, chat, id); ok {
			w.emit(Event{Kind: EvDeleted, ConvID: chat, TS: []string{id}})
		}
	case waE2E.ProtocolMessage_MESSAGE_EDIT:
		text := waDescribe(chat, id, p.GetEditedMessage()).Text
		if text == "" {
			return
		}
		if err := w.cache.edit(ctx, chat, id, text); err != nil {
			return
		}
		if m, ok := w.cache.msg(ctx, chat, id); ok {
			w.emit(Event{Kind: EvEdited, ConvID: chat, Msg: w.message(m)})
		}
	}
}

func (w *WhatsApp) reaction(ctx context.Context, chat, sender string, r *waE2E.ReactionMessage) {
	key := r.GetKey()
	if key == nil || key.GetID() == "" {
		return
	}
	m, ok := w.cache.msg(ctx, chat, key.GetID())
	if !ok {
		return
	}
	if m.Reacts == nil {
		m.Reacts = map[string]string{}
	}
	if r.GetText() == "" {
		delete(m.Reacts, sender)
	} else {
		m.Reacts[sender] = r.GetText()
	}
	if err := w.cache.setReacts(ctx, chat, m.ID, m.Reacts); err != nil {
		return
	}
	w.emit(Event{Kind: EvReactions, ConvID: chat, Msg: w.message(m)})
}

func (w *WhatsApp) historySync(ctx context.Context, sync *events.HistorySync) {
	for _, src := range sync.Data.GetConversations() {
		jid, err := types.ParseJID(src.GetID())
		if err != nil || ignoredChat(jid) {
			continue
		}
		chat := w.canon(jid, types.EmptyJID)
		kind := kindOf(jid)
		name := firstNonEmpty(src.GetName(), src.GetDisplayName())
		var last time.Time
		for _, item := range src.GetMessages() {
			web := item.GetMessage()
			if web == nil || web.GetKey() == nil || web.GetMessage() == nil || web.GetKey().GetID() == "" {
				continue
			}
			key := web.GetKey()
			at := historyTimestamp(web)
			sender := chat
			if key.GetParticipant() != "" {
				if participant, err := types.ParseJID(key.GetParticipant()); err == nil {
					sender = w.canon(participant, types.EmptyJID)
				} else {
					sender = userKey(key.GetParticipant())
				}
			}
			if key.GetFromMe() {
				sender = w.me
			}
			if p := web.GetMessage().GetProtocolMessage(); p != nil || web.GetMessage().GetReactionMessage() != nil {
				continue // edits and reactions in a sync are already applied to what they change
			}
			m, ok := w.parse(chat, sender, key.GetFromMe(), key.GetID(), web.GetPushName(), at, web.GetMessage(), false)
			if !ok {
				continue
			}
			if m.At.After(last) {
				last = m.At
			}
			_, corrected, err := w.cache.putHistoryMsg(ctx, m)
			if err != nil {
				continue
			}
			if corrected {
				w.emit(Event{Kind: EvEdited, ConvID: chat, Msg: w.message(m)})
			}
		}
		if last.IsZero() && src.GetConversationTimestamp() > 0 {
			last = time.Unix(int64(src.GetConversationTimestamp()), 0)
		}
		_, existed := w.cache.conv(ctx, chat)
		unread := int(src.GetUnreadCount())
		if existed {
			unread = 0
		}
		if err := w.cache.putConv(ctx, waConv{ID: chat, Name: name, Kind: kind, Unread: unread, LastAt: last,
			Muted: src.GetMuteEndTime() > 0, Pinned: src.GetPinned() > 0, Archived: src.GetArchived()}); err != nil {
			continue
		}
		if err := w.cache.syncConvLastAt(ctx, chat); err != nil {
			continue
		}
		if existed {
			continue
		}
		c, _ := w.cache.conv(ctx, chat)
		v := w.conversation(c)
		w.emit(Event{Kind: EvConv, ConvID: chat, Conv: &v})
	}
	go w.refreshNames(ctx)
}

// historyTimestamp prefers WhatsApp's client-to-server timestamp. During a
// linked-device history replay, MessageTimestamp can be the replay time for
// every message rather than when each was actually sent.
func historyTimestamp(web *waWeb.WebMessageInfo) time.Time {
	stamp := web.GetMessageC2STimestamp()
	if stamp == 0 {
		stamp = web.GetMessageTimestamp()
	}
	return time.Unix(int64(stamp), 0)
}
