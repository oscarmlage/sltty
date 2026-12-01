package chat

// Turning WhatsApp's protobuf messages into what the TUI shows.

import (
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
)

// waContent is what a message says: its text, its pictures and files, and the
// message it answers.
type waContent struct {
	Text     string
	Files    []File
	Media    bool   // a download can fetch something for it
	QuoteID  string // the quoted message's ID
	QuoteBy  string // its sender's JID, in groups
	QuoteTxt string
}

// waFileID names an attachment: the conversation and message it came with.
func waFileID(conv, msg string) string { return conv + "|" + msg }

func splitWaFileID(id string) (conv, msg string, ok bool) {
	conv, msg, ok = strings.Cut(id, "|")
	return conv, msg, ok && conv != "" && msg != ""
}

// waDescribe reads the visible part of a message. Messages with nothing to
// show (protocol notices, key distribution) come back empty.
func waDescribe(conv, id string, m *waE2E.Message) waContent {
	var c waContent
	if m == nil {
		return c
	}
	var ctx *waE2E.ContextInfo
	caption := func(text, label string) {
		switch {
		case text != "" && label != "":
			c.Text = label + " " + text
		case text != "":
			c.Text = text
		default:
			c.Text = label
		}
	}
	switch {
	case m.GetConversation() != "":
		c.Text = m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		x := m.GetExtendedTextMessage()
		c.Text, ctx = x.GetText(), x.GetContextInfo()
	case m.GetImageMessage() != nil:
		x := m.GetImageMessage()
		ctx, c.Media = x.GetContextInfo(), true
		c.Text = x.GetCaption()
		c.Files = []File{{ID: waFileID(conv, id), Name: "image", Mime: orMime(x.GetMimetype(), "image/jpeg"), W: int(x.GetWidth()), H: int(x.GetHeight())}}
	case m.GetVideoMessage() != nil:
		x := m.GetVideoMessage()
		ctx, c.Media = x.GetContextInfo(), true
		caption(x.GetCaption(), "🎬 video")
		c.Files = []File{{ID: waFileID(conv, id), Name: "video", Mime: orMime(x.GetMimetype(), "video/mp4"), W: int(x.GetWidth()), H: int(x.GetHeight())}}
	case m.GetAudioMessage() != nil:
		x := m.GetAudioMessage()
		ctx, c.Media = x.GetContextInfo(), true
		label := "🎵 audio"
		if x.GetPTT() {
			label = "🎤 voice message"
		}
		if s := x.GetSeconds(); s > 0 {
			label += fmt.Sprintf(" (%d:%02d)", s/60, s%60)
		}
		c.Text = label
		c.Files = []File{{ID: waFileID(conv, id), Name: "audio", Mime: orMime(x.GetMimetype(), "audio/ogg")}}
	case m.GetDocumentMessage() != nil:
		x := m.GetDocumentMessage()
		ctx, c.Media = x.GetContextInfo(), true
		name := x.GetFileName()
		if name == "" {
			name = x.GetTitle()
		}
		if name == "" {
			name = "document"
		}
		caption(x.GetCaption(), "📄 "+name)
		c.Files = []File{{ID: waFileID(conv, id), Name: name, Mime: orMime(x.GetMimetype(), "application/octet-stream")}}
	case m.GetStickerMessage() != nil:
		x := m.GetStickerMessage()
		ctx = x.GetContextInfo()
		c.Text = "🏷 sticker"
	case m.GetLocationMessage() != nil:
		x := m.GetLocationMessage()
		ctx = x.GetContextInfo()
		c.Text = fmt.Sprintf("📍 %s %.5f,%.5f", strings.TrimSpace(x.GetName()+" "+x.GetAddress()), x.GetDegreesLatitude(), x.GetDegreesLongitude())
		c.Text = strings.Join(strings.Fields(c.Text), " ")
	case m.GetContactMessage() != nil:
		x := m.GetContactMessage()
		ctx = x.GetContextInfo()
		c.Text = "👤 " + x.GetDisplayName()
	case m.GetPollCreationMessage() != nil:
		c.Text = "📊 " + m.GetPollCreationMessage().GetName()
		ctx = m.GetPollCreationMessage().GetContextInfo()
	}
	if ctx != nil && ctx.GetStanzaID() != "" {
		c.QuoteID, c.QuoteBy = ctx.GetStanzaID(), ctx.GetParticipant()
		if q := ctx.GetQuotedMessage(); q != nil {
			c.QuoteTxt = firstLine(waDescribe(conv, ctx.GetStanzaID(), q).Text)
		}
	}
	return c
}

func orMime(m, def string) string {
	if m == "" {
		return def
	}
	return m
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// waDownloadable finds the media of a message, to download it.
func waDownloadable(m *waE2E.Message) (kind string, thumb []byte, size uint64) {
	switch {
	case m.GetImageMessage() != nil:
		x := m.GetImageMessage()
		return "image", x.GetJPEGThumbnail(), x.GetFileLength()
	case m.GetVideoMessage() != nil:
		x := m.GetVideoMessage()
		return "video", x.GetJPEGThumbnail(), x.GetFileLength()
	case m.GetAudioMessage() != nil:
		return "audio", nil, m.GetAudioMessage().GetFileLength()
	case m.GetDocumentMessage() != nil:
		x := m.GetDocumentMessage()
		return "document", x.GetJPEGThumbnail(), x.GetFileLength()
	}
	return "", nil, 0
}
