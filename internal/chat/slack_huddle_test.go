package chat

import (
	"strings"
	"testing"
)

func TestHuddleNoticesAreQuietSystemLines(t *testing.T) {
	s := &Slack{creds: Credentials{TeamID: "T1"}, users: map[string]string{}, urls: map[string]string{}}

	start := s.message(slackMessage{TS: "1.0", Channel: "C1", Text: "A huddle started", Subtype: "huddle_thread"})
	if !strings.HasPrefix(start.Text, "_🎧 A huddle started_") || !strings.Contains(start.Text, "(https://app.slack.com/huddle/T1/C1)") {
		t.Fatalf("started: %q", start.Text)
	}

	// By its text alone, as slackbot posts it, with no channel to link.
	bare := s.message(slackMessage{TS: "1.1", Text: "A huddle started", BotID: "B1", Username: "slackbot"})
	if bare.Text != "_🎧 A huddle started_" {
		t.Fatalf("bare: %q", bare.Text)
	}

	end := s.message(slackMessage{TS: "2.0", Channel: "C1", Text: "The huddle ended", Room: &struct {
		HasEnded  bool  `json:"has_ended"`
		DateStart int64 `json:"date_start"`
		DateEnd   int64 `json:"date_end"`
	}{true, 1000, 1000 + 12*60}})
	if end.Text != "_🎧 The huddle ended · 12 min_" {
		t.Fatalf("ended: %q", end.Text)
	}

	if m := s.message(slackMessage{TS: "3.0", Text: "a huddle of ideas"}); strings.Contains(m.Text, "🎧") {
		t.Fatalf("an ordinary message: %q", m.Text)
	}
}
