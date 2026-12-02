package chat

// WhatsApp's linked-device protocol delivers history once, when the device is
// paired, and does not keep it for us. This cache keeps the conversations and
// messages sltty has seen in an owner-only SQLite file next to the session, so
// a restart shows them again. It holds message text, which is as private as
// the session itself: it is removed by `sltty logout whatsapp`.

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// WhatsAppCachePath is the local copy of messages WhatsApp has delivered.
func WhatsAppCachePath() string {
	return filepath.Join(userConfigBase(), "sltty", "whatsapp-cache.db")
}

// historyLimit caps how many messages of one conversation are loaded.
const historyLimit = 500

type waCache struct{ db *sql.DB }

// waConv is a conversation as stored.
type waConv struct {
	ID       string
	Name     string
	Kind     Kind
	Unread   int
	LastAt   time.Time
	Muted    bool
	Pinned   bool
	Archived bool
}

// waMsg is a message as stored. Sender is a JID; its display name is resolved
// when the message is read, so a name learned later fixes old messages too.
type waMsg struct {
	Conv, ID, Sender, Push string
	Mine                   bool
	Text                   string
	At                     time.Time
	Edited                 bool
	QuoteWho, QuoteText    string
	Files                  []File
	Reacts                 map[string]string // reactor JID -> emoji
	Raw                    []byte            // the protobuf, for media downloads
	Read                   bool              // incoming and already read (or nothing to acknowledge)
}

const waSchema = `
CREATE TABLE IF NOT EXISTS convs(
	id TEXT PRIMARY KEY, name TEXT NOT NULL, kind INTEGER NOT NULL,
	unread INTEGER NOT NULL DEFAULT 0, last_at INTEGER NOT NULL DEFAULT 0,
	muted INTEGER NOT NULL DEFAULT 0, pinned INTEGER NOT NULL DEFAULT 0,
	archived INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS msgs(
	conv TEXT NOT NULL, id TEXT NOT NULL, sender TEXT NOT NULL, push TEXT NOT NULL DEFAULT '',
	mine INTEGER NOT NULL, text TEXT NOT NULL, at INTEGER NOT NULL,
	edited INTEGER NOT NULL DEFAULT 0, quote_who TEXT NOT NULL DEFAULT '', quote_text TEXT NOT NULL DEFAULT '',
	files TEXT NOT NULL DEFAULT '[]', reacts TEXT NOT NULL DEFAULT '{}', raw BLOB,
	read INTEGER NOT NULL DEFAULT 1,
	PRIMARY KEY(conv, id));
CREATE INDEX IF NOT EXISTS msgs_conv_at ON msgs(conv, at);`

func openWaCache(path string) (*waCache, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Create the file private before SQLite does, then fix an older loose one.
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		f.Close()
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; the data is small and local
	if _, err := db.Exec(waSchema); err != nil {
		db.Close()
		return nil, err
	}
	return &waCache{db: db}, nil
}

func (c *waCache) Close() error { return c.db.Close() }

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// putConv inserts a conversation or refreshes its name, kind and flags. A
// name never goes back to empty, and last_at only moves forward.
func (c *waCache) putConv(ctx context.Context, v waConv) error {
	last := int64(0) // an unknown time is 0, not the year 1
	if !v.LastAt.IsZero() {
		last = v.LastAt.UnixMilli()
	}
	_, err := c.db.ExecContext(ctx, `
INSERT INTO convs(id,name,kind,unread,last_at,muted,pinned,archived) VALUES(?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET
	name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE convs.name END,
	kind=excluded.kind,
	last_at=MAX(convs.last_at, excluded.last_at)`,
		v.ID, v.Name, int(v.Kind), v.Unread, last, b2i(v.Muted), b2i(v.Pinned), b2i(v.Archived))
	return err
}

func (c *waCache) setConvFlag(ctx context.Context, id, col string, on bool) error {
	switch col {
	case "muted", "pinned", "archived":
	default:
		panic("waCache: unknown flag " + col)
	}
	_, err := c.db.ExecContext(ctx, "UPDATE convs SET "+col+"=? WHERE id=?", b2i(on), id)
	return err
}

func (c *waCache) setUnread(ctx context.Context, id string, n int) error {
	_, err := c.db.ExecContext(ctx, "UPDATE convs SET unread=? WHERE id=?", max(n, 0), id)
	return err
}

func (c *waCache) addUnread(ctx context.Context, id string, n int) error {
	_, err := c.db.ExecContext(ctx, "UPDATE convs SET unread=unread+? WHERE id=?", n, id)
	return err
}

func (c *waCache) conv(ctx context.Context, id string) (waConv, bool) {
	row := c.db.QueryRowContext(ctx, `SELECT id,name,kind,unread,last_at,muted,pinned,archived FROM convs WHERE id=?`, id)
	v, err := scanConv(row)
	return v, err == nil
}

type scanner interface{ Scan(...any) error }

func scanConv(r scanner) (waConv, error) {
	var v waConv
	var kind, last, muted, pinned, archived int64
	if err := r.Scan(&v.ID, &v.Name, &kind, &v.Unread, &last, &muted, &pinned, &archived); err != nil {
		return v, err
	}
	v.Kind, v.LastAt = Kind(kind), time.UnixMilli(last)
	v.Muted, v.Pinned, v.Archived = muted != 0, pinned != 0, archived != 0
	return v, nil
}

func (c *waCache) convs(ctx context.Context) ([]waConv, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT id,name,kind,unread,last_at,muted,pinned,archived FROM convs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []waConv
	for rows.Next() {
		v, err := scanConv(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastAt.After(out[j].LastAt) })
	return out, rows.Err()
}

// putMsg stores a message; it reports false when it was already there (a
// history sync replays what the phone sent live, and the other way round).
func (c *waCache) putMsg(ctx context.Context, m waMsg) (bool, error) {
	files, _ := json.Marshal(m.Files)
	reacts, _ := json.Marshal(m.Reacts)
	if m.Files == nil {
		files = []byte("[]")
	}
	if m.Reacts == nil {
		reacts = []byte("{}")
	}
	res, err := c.db.ExecContext(ctx, `
INSERT OR IGNORE INTO msgs(conv,id,sender,push,mine,text,at,edited,quote_who,quote_text,files,reacts,raw,read)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.Conv, m.ID, m.Sender, m.Push, b2i(m.Mine), m.Text, m.At.UnixMilli(), b2i(m.Edited),
		m.QuoteWho, m.QuoteText, string(files), string(reacts), m.Raw, b2i(m.Read))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// putHistoryMsg inserts history, or corrects the time of a message that first
// arrived in the replay stream. WhatsApp can replay recent messages before
// its history blob, stamping that replay with the time it was delivered.
func (c *waCache) putHistoryMsg(ctx context.Context, m waMsg) (fresh, corrected bool, err error) {
	fresh, err = c.putMsg(ctx, m)
	if err != nil || fresh {
		return fresh, false, err
	}
	res, err := c.db.ExecContext(ctx, `UPDATE msgs SET at=? WHERE conv=? AND id=? AND at<>?`, m.At.UnixMilli(), m.Conv, m.ID, m.At.UnixMilli())
	if err != nil {
		return false, false, err
	}
	n, _ := res.RowsAffected()
	return false, n != 0, nil
}

// syncConvLastAt makes a conversation follow corrected history timestamps.
func (c *waCache) syncConvLastAt(ctx context.Context, id string) error {
	_, err := c.db.ExecContext(ctx, `UPDATE convs SET last_at=COALESCE((SELECT MAX(at) FROM msgs WHERE conv=?), last_at) WHERE id=?`, id, id)
	return err
}

const msgCols = `conv,id,sender,push,mine,text,at,edited,quote_who,quote_text,files,reacts,raw,read`

func scanMsg(r scanner) (waMsg, error) {
	var m waMsg
	var mine, at, edited, read int64
	var files, reacts string
	if err := r.Scan(&m.Conv, &m.ID, &m.Sender, &m.Push, &mine, &m.Text, &at, &edited,
		&m.QuoteWho, &m.QuoteText, &files, &reacts, &m.Raw, &read); err != nil {
		return m, err
	}
	m.Mine, m.At, m.Edited, m.Read = mine != 0, time.UnixMilli(at), edited != 0, read != 0
	_ = json.Unmarshal([]byte(files), &m.Files)
	_ = json.Unmarshal([]byte(reacts), &m.Reacts)
	return m, nil
}

func (c *waCache) msg(ctx context.Context, conv, id string) (waMsg, bool) {
	m, err := scanMsg(c.db.QueryRowContext(ctx, `SELECT `+msgCols+` FROM msgs WHERE conv=? AND id=?`, conv, id))
	return m, err == nil
}

// history is the newest historyLimit messages, oldest first.
func (c *waCache) history(ctx context.Context, conv string) ([]waMsg, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT `+msgCols+` FROM msgs WHERE conv=? ORDER BY at DESC, rowid DESC LIMIT ?`, conv, historyLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []waMsg
	for rows.Next() {
		m, err := scanMsg(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

// search finds messages whose text contains every word, newest first.
func (c *waCache) search(ctx context.Context, words []string, limit int) ([]waMsg, error) {
	q := `SELECT ` + msgCols + ` FROM msgs`
	var args []any
	for i, w := range words {
		if i == 0 {
			q += " WHERE "
		} else {
			q += " AND "
		}
		q += `text LIKE ? ESCAPE '\'`
		args = append(args, "%"+likeEscape(w)+"%")
	}
	q += " ORDER BY at DESC LIMIT ?"
	args = append(args, limit)
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []waMsg
	for rows.Next() {
		m, err := scanMsg(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (c *waCache) edit(ctx context.Context, conv, id, text string) error {
	_, err := c.db.ExecContext(ctx, `UPDATE msgs SET text=?, edited=1 WHERE conv=? AND id=?`, text, conv, id)
	return err
}

func (c *waCache) setReacts(ctx context.Context, conv, id string, reacts map[string]string) error {
	b, _ := json.Marshal(reacts)
	_, err := c.db.ExecContext(ctx, `UPDATE msgs SET reacts=? WHERE conv=? AND id=?`, string(b), conv, id)
	return err
}

func (c *waCache) remove(ctx context.Context, conv, id string) (bool, error) {
	res, err := c.db.ExecContext(ctx, `DELETE FROM msgs WHERE conv=? AND id=?`, conv, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// unreadIncoming lists incoming messages the phone has not been told are
// read, up to and including the one at or before ts.
func (c *waCache) unreadIncoming(ctx context.Context, conv string, upTo time.Time) ([]waMsg, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT `+msgCols+` FROM msgs WHERE conv=? AND mine=0 AND read=0 AND at<=? ORDER BY at`, conv, upTo.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []waMsg
	for rows.Next() {
		m, err := scanMsg(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (c *waCache) markRead(ctx context.Context, conv string, upTo time.Time) error {
	_, err := c.db.ExecContext(ctx, `UPDATE msgs SET read=1 WHERE conv=? AND read=0 AND at<=?`, conv, upTo.UnixMilli())
	return err
}
