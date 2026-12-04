package tui

// Links: `o` lists the links of the selected message and opens one by its
// hint key, Vimium style, so no click is ever needed.

import (
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/oscarmlage/sltty/internal/chat"
)

// hintKeys label the links: the first nine also answer to 1-9. Letters that
// navigate the list or copy its selected URL (y) are left out.
const hintKeys = "asdfewcmpuivbnz"

const attachmentTarget = "attachment:"

type link struct{ label, url string }

// openedMsg is the answer of the system opener.
type openedMsg struct{ err error }

// linkToken finds [label](url) and bare http(s) URLs, in reading order.
var linkToken = regexp.MustCompile(`\[([^\[\]]+)\]\((https?://[^)\s]+)\)|https?://[^\s<>()\[\]]+`)

// messageLinks are the distinct http(s) links of a message: in its text,
// the small print and its attachment cards.
func messageLinks(msg *chat.Message) []link {
	var out []link
	seen := map[string]bool{}
	add := func(label, url string) {
		url = strings.TrimRight(url, ".,;:!?'\"")
		if url == "" || seen[url] || !isWebURL(url) {
			return
		}
		seen[url] = true
		if label == "" {
			label = url
		}
		out = append(out, link{label, url})
	}
	scan := func(s string) {
		for _, m := range linkToken.FindAllStringSubmatch(s, -1) {
			if m[2] != "" {
				add(m[1], m[2])
			} else {
				add("", m[0])
			}
		}
	}
	scan(msg.Text)
	for _, c := range msg.Context {
		scan(c)
	}
	for _, a := range msg.Attachments {
		add(a.Title, a.TitleURL)
		scan(a.Pretext)
		scan(a.Text)
		for _, f := range a.Fields {
			scan(f.Value)
		}
	}
	return out
}

func isWebURL(u string) bool {
	return strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")
}

// openMessage is `o`, "open" for whatever a message carries. Only pictures
// (or videos): the viewer, a carousel when there are several. Otherwise the
// sheet of links and attachments, where a picture still opens in the viewer
// and anything else in the system's application.
func (m *model) openMessage(msg *chat.Message) tea.Cmd {
	if msg == nil {
		return nil
	}
	if len(msg.Files) > 0 && len(messageLinks(msg)) == 0 {
		media := true
		for _, f := range msg.Files {
			media = media && (f.IsImage() || f.IsVideo())
		}
		if media {
			return m.openViewer(msg, -1)
		}
	}
	// One attachment and nothing else: open it, no sheet to read first.
	if len(msg.Files) == 1 && len(messageLinks(msg)) == 0 {
		return m.openAttachment(msg.Files[0])
	}
	m.openLinks(msg)
	return nil
}

// openLinks lists the links of msg: the links of msg in a sheet, each with its hint key.
func (m *model) openLinks(msg *chat.Message) {
	if msg == nil {
		return
	}
	links := messageLinks(msg)
	if len(links)+len(msg.Files) == 0 {
		m.status = "no links or attachments in this message"
		return
	}
	rows := make([][2]string, 0, min(len(links)+len(msg.Files), len(hintKeys)))
	targets := make([]string, 0, cap(rows))
	files := map[string]chat.File{}
	add := func(text, target string) bool {
		if len(targets) == len(hintKeys) {
			return false
		}
		i := len(targets)
		hint := string(hintKeys[i])
		if i < 9 {
			hint += " " + fmt.Sprint(i+1)
		}
		rows, targets = append(rows, [2]string{hint, text}), append(targets, target)
		return true
	}
	for _, l := range links {
		text := l.url
		if l.label != l.url {
			text = l.label + "  " + dimStyle.Render(l.url)
		}
		if !add(text, l.url) {
			break
		}
	}
	for _, f := range msg.Files {
		target := attachmentTarget + f.ID
		files[target] = f
		text := "📎 " + f.Name
		if f.Mime != "" {
			text += dimStyle.Render("  " + f.Mime)
		}
		if !add(text, target) {
			break
		}
	}
	hint := "press a key to open it · enter opens the selected one"
	if len(targets) == 1 {
		hint = "press a or " + m.km.first(actLinks) + " to open it"
	}
	m.sheet = newSheet("Links & attachments", hint, rows)
	m.sheet.links, m.sheet.files = targets, files
	m.help = true
}

// linkKey opens the link a hint key (or enter, on the cursor; or the links
// key again, when there is only one) stands for.
func (m *model) linkKey(k string, a action) (tea.Cmd, bool) {
	s := m.sheet
	if k == "y" {
		rows := s.visible()
		if s.cursor < len(rows) && rows[s.cursor][0] != "" {
			i := strings.Index(hintKeys, rows[s.cursor][0][:1])
			if i >= 0 && i < len(s.links) {
				target := s.links[i]
				if f, ok := s.files[target]; ok {
					m.status = "copied attachment name"
					return tea.SetClipboard(f.Name), true
				}
				m.status = "copied link"
				return tea.SetClipboard(target), true
			}
		}
		return nil, true
	}
	i := -1
	switch {
	case len(k) == 1 && k >= "1" && k <= "9":
		i = int(k[0] - '1')
	case len(k) == 1 && strings.Contains(hintKeys, k):
		i = strings.Index(hintKeys, k)
	case a == actLinks && len(s.links) == 1:
		i = 0 // o o: the only link, without reading its hint
	case a == actOpen || a == actLinks: // o again: the selected one
		if rows := s.visible(); s.cursor < len(rows) && rows[s.cursor][0] != "" {
			i = strings.Index(hintKeys, rows[s.cursor][0][:1])
		}
	}
	if i < 0 || i >= len(s.links) {
		return nil, false
	}
	target := s.links[i]
	m.closeSheet()
	if f, ok := s.files[target]; ok {
		if f.IsImage() && m.imgs.active() {
			if msg := m.target(); msg != nil {
				for fi, mf := range msg.Files {
					if mf.ID == f.ID {
						return m.openViewer(msg, fi), true
					}
				}
			}
		}
		return m.openAttachment(f), true
	}
	m.status = "opening " + target
	return func() tea.Msg {
		if err := openURL(target); err != nil {
			return openedMsg{fmt.Errorf("opening %s: %w", target, err)}
		}
		return openedMsg{}
	}, true
}

// openURL hands a link to the system's opener. It is a variable so tests do
// not launch a browser. Only http(s) links ever get here.
var openURL = func(u string) error {
	if !isWebURL(u) {
		return fmt.Errorf("not a web link")
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// linkAt is the URL of the hyperlink drawn at column col of a rendered row,
// read from the OSC-8 marks the renderer put around each link's label.
func linkAt(row string, col int) string {
	cur, x := "", 0
	for i := 0; i < len(row); {
		if row[i] == '\x1b' && i+1 < len(row) {
			switch row[i+1] {
			case ']': // OSC, ended by ST (ESC \) or BEL
				end, n := len(row), 0
				if j := strings.Index(row[i:], "\x1b\\"); j >= 0 {
					end, n = i+j, 2
				}
				if j := strings.IndexByte(row[i:], '\a'); j >= 0 && i+j < end {
					end, n = i+j, 1
				}
				if body := row[i+2 : end]; strings.HasPrefix(body, "8;") {
					_, cur, _ = strings.Cut(body[2:], ";")
				}
				i = end + n
				continue
			case '[': // CSI, ended by a byte in @..~
				j := i + 2
				for j < len(row) && (row[j] < 0x40 || row[j] > 0x7e) {
					j++
				}
				i = j + 1
				continue
			}
		}
		g, w := ansi.FirstGraphemeCluster(row[i:], ansi.GraphemeWidth)
		if g == "" {
			break
		}
		if col >= x && col < x+max(w, 1) {
			if isWebURL(cur) {
				return cur
			}
			return ""
		}
		x += w
		i += len(g)
	}
	return ""
}

// clickLink opens the link under a click in a message pane, if any.
func (m *model) clickLink(p pane, x, y int) tea.Cmd {
	rows := m.layout.chatText
	if p == paneThread {
		rows = m.layout.threadText
	}
	if y < 0 || y >= len(rows) || m.messageAt(p, y) < 0 {
		return nil
	}
	origin := m.paneX(p)
	if boxed() {
		origin++
	}
	u := linkAt(rows[y], x-origin)
	if u == "" {
		return nil
	}
	m.status = "opening " + u
	return func() tea.Msg {
		if err := openURL(u); err != nil {
			return openedMsg{fmt.Errorf("opening %s: %w", u, err)}
		}
		return openedMsg{}
	}
}
