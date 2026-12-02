package chat

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

var waSelf = types.JID{User: "34600000000", Server: types.DefaultUserServer, Device: 3}

type testLIDs struct{ pn types.JID }

func (l testLIDs) PutManyLIDMappings(context.Context, []store.LIDMapping) error { return nil }
func (l testLIDs) PutLIDMapping(context.Context, types.JID, types.JID) error    { return nil }
func (l testLIDs) GetPNForLID(context.Context, types.JID) (types.JID, error)    { return l.pn, nil }
func (l testLIDs) GetLIDForPN(context.Context, types.JID) (types.JID, error) {
	return types.EmptyJID, nil
}
func (l testLIDs) GetManyLIDsForPNs(context.Context, []types.JID) (map[types.JID]types.JID, error) {
	return nil, nil
}

func newTestWA(t *testing.T) (*WhatsApp, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cache.db")
	c, err := openWaCache(path)
	if err != nil {
		t.Fatal(err)
	}
	w := newWhatsApp(c, waSelf)
	t.Cleanup(w.Close)
	return w, path
}

func drain(w *WhatsApp) []Event {
	var out []Event
	for {
		select {
		case e := <-w.events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func dmEvent(id, from, text string, mine bool) *events.Message {
	chat := types.JID{User: from, Server: types.DefaultUserServer}
	sender := chat
	if mine {
		sender = waSelf.ToNonAD()
	}
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: mine},
			ID:            id, PushName: "Ana", Timestamp: time.Now(),
		},
		Message: &waE2E.Message{Conversation: proto.String(text)},
	}
}

func TestWhatsAppCacheIsPrivateAndSurvivesRestart(t *testing.T) {
	w, path := newTestWA(t)
	w.handle(dmEvent("A1", "34611111111", "hola", false))
	w.Close()

	if st, err := os.Stat(path); err != nil || st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("cache must be owner-only: %v %v", st, err)
	}
	c, err := openWaCache(path)
	if err != nil {
		t.Fatal(err)
	}
	w2 := newWhatsApp(c, waSelf)
	defer w2.Close()
	convs, _ := w2.Conversations(context.Background())
	if len(convs) != 1 || convs[0].Name != "Ana" || convs[0].Unread != 1 || convs[0].Kind != DM {
		t.Fatalf("conversations after restart: %+v", convs)
	}
	hist, _ := w2.History(context.Background(), convs[0].ID)
	if len(hist) != 1 || hist[0].Text != "hola" || hist[0].User != "Ana" {
		t.Fatalf("history after restart: %+v", hist)
	}
}

func TestWhatsAppNameUsesMappedPhoneContact(t *testing.T) {
	lid := types.JID{User: "277704045813968", Server: types.HiddenUserServer}
	pn := types.JID{User: "34659749388", Server: types.DefaultUserServer}
	w := &WhatsApp{client: whatsmeow.NewClient(&store.Device{LIDs: testLIDs{pn}}, nil), names: map[string]string{pn.String(): "Anita Carballeira Álvarez"}}
	if got := w.nameOf(lid.String(), ""); got != "Anita Carballeira Álvarez" {
		t.Fatalf("nameOf LID = %q", got)
	}
}

func TestHistoryTimestampUsesTheOriginalSendTime(t *testing.T) {
	sent := time.Date(2026, 12, 1, 20, 23, 0, 0, time.Local)
	replay := sent.Add(16*time.Hour + 34*time.Minute)
	web := &waWeb.WebMessageInfo{MessageTimestamp: proto.Uint64(uint64(replay.Unix())), MessageC2STimestamp: proto.Uint64(uint64(sent.Unix()))}
	if got := historyTimestamp(web); !got.Equal(sent) {
		t.Fatalf("history time %v, want original %v", got, sent)
	}
	web.MessageC2STimestamp = nil
	if got := historyTimestamp(web); !got.Equal(replay) {
		t.Fatalf("history fallback %v, want %v", got, replay)
	}
}

func TestHistoryCorrectsAReplayedMessageTimestamp(t *testing.T) {
	w, _ := newTestWA(t)
	ctx := context.Background()
	w.handle(dmEvent("A1", "34611111111", "hola", false))
	chat := "34611111111@s.whatsapp.net"
	old := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
	fresh, corrected, err := w.cache.putHistoryMsg(ctx, waMsg{Conv: chat, ID: "A1", Sender: chat, Push: "Ana", Text: "hola", At: old})
	if err != nil || fresh || !corrected {
		t.Fatalf("history correction fresh=%v corrected=%v err=%v", fresh, corrected, err)
	}
	if err := w.cache.syncConvLastAt(ctx, chat); err != nil {
		t.Fatal(err)
	}
	hist, _ := w.History(ctx, chat)
	conv, ok := w.cache.conv(ctx, chat)
	if len(hist) != 1 || !hist[0].At.Equal(old) || !ok || !conv.LastAt.Equal(old) {
		t.Fatalf("corrected history=%+v conversation=%+v", hist, conv)
	}
}

func TestWhatsAppDuplicateMessageIsIgnored(t *testing.T) {
	w, _ := newTestWA(t)
	e := dmEvent("A1", "34611111111", "hola", false)
	w.handle(e)
	w.handle(e)
	convs, _ := w.Conversations(context.Background())
	hist, _ := w.History(context.Background(), convs[0].ID)
	if len(hist) != 1 || convs[0].Unread != 1 {
		t.Fatalf("replayed message counted twice: %d msgs, %d unread", len(hist), convs[0].Unread)
	}
	var msgs int
	for _, ev := range drain(w) {
		if ev.Kind == EvMessage {
			msgs++
		}
	}
	if msgs != 1 {
		t.Fatalf("EvMessage emitted %d times", msgs)
	}
}

func TestWhatsAppOwnMessageDoesNotNameTheChat(t *testing.T) {
	w, _ := newTestWA(t)
	// Sent from the phone first: the push name on it is the user's own.
	w.handle(dmEvent("M1", "34622222222", "hi", true))
	convs, _ := w.Conversations(context.Background())
	if convs[0].Name != "34622222222" || convs[0].Unread != 0 {
		t.Fatalf("own message named the chat after the user or counted unread: %+v", convs[0])
	}
	w.handle(dmEvent("M2", "34622222222", "hello", false))
	convs, _ = w.Conversations(context.Background())
	if convs[0].Name != "Ana" {
		t.Fatalf("the other person's name should win: %+v", convs[0])
	}
}

func TestWhatsAppEditDeleteAndReaction(t *testing.T) {
	w, _ := newTestWA(t)
	ctx := context.Background()
	w.handle(dmEvent("A1", "34611111111", "hola", false))
	chat := "34611111111@s.whatsapp.net"
	drain(w)

	key := &waCommon.MessageKey{ID: proto.String("A1")}
	w.handle(&events.Message{
		Info: dmEvent("E1", "34611111111", "", false).Info,
		Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Key: key, Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
			EditedMessage: &waE2E.Message{Conversation: proto.String("hola!")}}},
	})
	hist, _ := w.History(ctx, chat)
	if hist[0].Text != "hola!" || !hist[0].Edited {
		t.Fatalf("edit not applied: %+v", hist[0])
	}

	w.handle(&events.Message{
		Info: dmEvent("R1", "34611111111", "", false).Info,
		Message: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
			Key: key, Text: proto.String("👍")}},
	})
	hist, _ = w.History(ctx, chat)
	if len(hist[0].Reactions) != 1 || hist[0].Reactions[0].Emoji != "👍" || hist[0].Reactions[0].Mine {
		t.Fatalf("reaction not applied: %+v", hist[0].Reactions)
	}
	w.handle(&events.Message{
		Info: dmEvent("R2", "34611111111", "", false).Info,
		Message: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
			Key: key, Text: proto.String("")}},
	})
	hist, _ = w.History(ctx, chat)
	if len(hist[0].Reactions) != 0 {
		t.Fatalf("empty reaction should remove it: %+v", hist[0].Reactions)
	}

	w.handle(&events.Message{
		Info: dmEvent("D1", "34611111111", "", false).Info,
		Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Key: key, Type: waE2E.ProtocolMessage_REVOKE.Enum()}},
	})
	if hist, _ = w.History(ctx, chat); len(hist) != 0 {
		t.Fatalf("revoked message still there: %+v", hist)
	}
	kinds := map[EventKind]bool{}
	for _, e := range drain(w) {
		kinds[e.Kind] = true
	}
	for _, k := range []EventKind{EvEdited, EvReactions, EvDeleted} {
		if !kinds[k] {
			t.Errorf("missing event kind %d", k)
		}
	}
}

func TestWhatsAppQuoteAndMedia(t *testing.T) {
	w, _ := newTestWA(t)
	ctx := context.Background()
	e := dmEvent("Q1", "34611111111", "", false)
	e.Message = &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("mira"), Mimetype: proto.String("image/png"),
		Width: proto.Uint32(10), Height: proto.Uint32(20), JPEGThumbnail: []byte{1, 2, 3},
		FileLength:  proto.Uint64(3),
		ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("X"), Participant: proto.String("34600000000@s.whatsapp.net"), QuotedMessage: &waE2E.Message{Conversation: proto.String("antes\nsegunda")}},
	}}
	w.handle(e)
	chat := "34611111111@s.whatsapp.net"
	hist, _ := w.History(ctx, chat)
	m := hist[0]
	if m.Text != "mira" || len(m.Files) != 1 || !m.Files[0].IsImage() || m.Files[0].W != 10 || m.Files[0].H != 20 {
		t.Fatalf("image not parsed: %+v", m)
	}
	if m.Quote == nil || m.Quote.Text != "antes" || m.Quote.Who != w.Me() {
		t.Fatalf("quote not parsed: %+v", m.Quote)
	}
	thumb, err := w.File(ctx, m.Files[0].ID)
	if err != nil || len(thumb) != 3 {
		t.Fatalf("thumbnail: %v %v", thumb, err)
	}
	if _, err := w.File(ctx, "nonsense"); err == nil {
		t.Fatal("unknown file ID should fail")
	}
	if _, err := w.File(ctx, "avatar:not-a-jid"); err == nil {
		t.Fatal("invalid avatar ID should fail")
	}
}

func TestWhatsAppSearchAndSkippedChats(t *testing.T) {
	w, _ := newTestWA(t)
	ctx := context.Background()
	w.handle(dmEvent("A1", "34611111111", "50% off_today", false))
	w.handle(dmEvent("A2", "34611111111", "nothing", false))
	status := dmEvent("S1", "status", "story", false)
	status.Info.Chat = types.StatusBroadcastJID
	w.handle(status)
	empty := dmEvent("N1", "34611111111", "", false)
	empty.Message = &waE2E.Message{}
	w.handle(empty)

	hits, _ := w.Search(ctx, "50% off_")
	if len(hits) != 1 || hits[0].Msg.TS != "A1" {
		t.Fatalf("LIKE wildcards must be literal: %+v", hits)
	}
	if hits, _ = w.Search(ctx, "from:nobody off"); len(hits) != 0 {
		t.Fatalf("from: filter ignored: %+v", hits)
	}
	if convs, _ := w.Conversations(ctx); len(convs) != 1 {
		t.Fatalf("status broadcasts must not become chats: %+v", convs)
	}
	hist, _ := w.History(ctx, "34611111111@s.whatsapp.net")
	if len(hist) != 2 {
		t.Fatalf("empty messages must not be stored: %+v", hist)
	}
}

func TestWhatsAppMarkAndReadElsewhere(t *testing.T) {
	w, _ := newTestWA(t)
	ctx := context.Background()
	chat := "34611111111@s.whatsapp.net"
	w.handle(dmEvent("A1", "34611111111", "uno", false))
	w.handle(dmEvent("A2", "34611111111", "dos", false))
	if err := w.Mark(ctx, chat, "A2"); err != nil { // no client: only the local state moves
		t.Fatal(err)
	}
	if convs, _ := w.Conversations(ctx); convs[0].Unread != 0 {
		t.Fatalf("Mark should clear unread: %+v", convs[0])
	}
	if p, _ := w.cache.unreadIncoming(ctx, chat, time.Now().Add(time.Hour)); len(p) != 0 {
		t.Fatalf("messages still pending a read receipt: %+v", p)
	}

	w.handle(dmEvent("A3", "34611111111", "tres", false))
	drain(w)
	w.handle(&events.Receipt{MessageSource: types.MessageSource{Chat: types.JID{User: "34611111111", Server: types.DefaultUserServer}}, Type: types.ReceiptTypeReadSelf})
	var read bool
	for _, e := range drain(w) {
		read = read || e.Kind == EvRead && e.ConvID == chat && e.Unread == 0
	}
	if !read {
		t.Fatal("a read on the phone should emit EvRead")
	}
	if convs, _ := w.Conversations(ctx); convs[0].Unread != 0 {
		t.Fatalf("unread after phone read: %+v", convs[0])
	}
}

func TestWhatsAppSectionsAndOrder(t *testing.T) {
	w, _ := newTestWA(t)
	ctx := context.Background()
	w.handle(dmEvent("A1", "34611111111", "uno", false))
	time.Sleep(2 * time.Millisecond)
	w.handle(dmEvent("B1", "34622222222", "dos", false))
	w.handle(&events.Archive{JID: types.JID{User: "34611111111", Server: types.DefaultUserServer}, Action: archiveAction(true)})
	w.handle(&events.Pin{JID: types.JID{User: "34622222222", Server: types.DefaultUserServer}, Action: pinAction(true)})
	convs, _ := w.Conversations(ctx)
	if len(convs) != 2 || convs[0].Section != "Pinned" || convs[1].Section != "Archived" || !convs[1].Folded {
		t.Fatalf("sections: %+v", convs)
	}
}

func TestWhatsAppFileIDsAndLogout(t *testing.T) {
	if c, m, ok := splitWaFileID("a@s.whatsapp.net|X1"); !ok || c != "a@s.whatsapp.net" || m != "X1" {
		t.Fatal("file ID round trip")
	}
	if _, _, ok := splitWaFileID("|x"); ok {
		t.Fatal("empty conversation must be rejected")
	}
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	for _, p := range []string{WhatsAppSessionPath(), WhatsAppCachePath(), WhatsAppCachePath() + "-wal"} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := WhatsAppLogout(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{WhatsAppSessionPath(), WhatsAppCachePath(), WhatsAppCachePath() + "-wal"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s survived logout", p)
		}
	}
}

func archiveAction(on bool) *waSyncAction.ArchiveChatAction {
	return &waSyncAction.ArchiveChatAction{Archived: proto.Bool(on)}
}

func pinAction(on bool) *waSyncAction.PinAction {
	return &waSyncAction.PinAction{Pinned: proto.Bool(on)}
}

func TestWhatsAppSessionStoreIsPrivate(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	s, err := openWhatsAppStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if st, err := os.Stat(WhatsAppSessionPath()); err != nil || st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("session keys must be owner-only: %v %v", st, err)
	}
}

func TestWhatsAppPreviewNeedsNoNetworkWithoutOne(t *testing.T) {
	w, _ := newTestWA(t)
	ctx := context.Background()
	e := dmEvent("D1", "34611111111", "", false)
	e.Message = &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("a.pdf"), Mimetype: proto.String("application/pdf")}}
	w.handle(e)
	hist, _ := w.History(ctx, "34611111111@s.whatsapp.net")
	if len(hist) != 1 || len(hist[0].Files) != 1 || hist[0].Text != "📄 a.pdf" {
		t.Fatalf("document: %+v", hist)
	}
	if _, err := w.File(ctx, hist[0].Files[0].ID); err == nil {
		t.Fatal("a document has no preview")
	}
	// A picture without a preview is fetched: with no connection that is an error, not a panic.
	i := dmEvent("I1", "34611111111", "", false)
	i.Message = &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/png"), FileLength: proto.Uint64(10)}}
	w.handle(i)
	if _, err := w.File(ctx, waFileID("34611111111@s.whatsapp.net", "I1")); err == nil {
		t.Fatal("expected an error without a connection")
	}
}

func TestWhatsAppSeparatesChatsFromGroups(t *testing.T) {
	w, _ := newTestWA(t)
	ctx := context.Background()
	group := dmEvent("G1", "120363300835736282", "hola grupo", false)
	group.Info.Chat = types.JID{User: "120363300835736282", Server: types.GroupServer}
	group.Info.IsGroup = true
	group.Info.Sender = types.JID{User: "34611111111", Server: types.DefaultUserServer}
	w.handle(group)
	time.Sleep(2 * time.Millisecond)
	w.handle(dmEvent("A1", "34622222222", "hola", false))
	convs, _ := w.Conversations(ctx)
	if len(convs) != 2 || convs[0].Section != "Chats" || convs[0].Kind != DM ||
		convs[1].Section != "Groups" || convs[1].Kind != Channel || convs[1].SectionEmoji == "" {
		t.Fatalf("chats before groups expected: %+v", convs)
	}
	// An archived group goes to Archived, not Groups.
	w.handle(&events.Archive{JID: types.JID{User: "120363300835736282", Server: types.GroupServer}, Action: archiveAction(true)})
	if convs, _ = w.Conversations(ctx); convs[1].Section != "Archived" {
		t.Fatalf("archived group: %+v", convs[1])
	}
}
