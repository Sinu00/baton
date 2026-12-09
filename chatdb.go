package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"net/url"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ChatDB reads ~/Library/Messages/chat.db, read-only. Every operation opens a
// fresh connection and closes it when done: a long-lived connection goes stale
// while Messages rewrites the WAL.
type ChatDB struct{ Path string }

func (c ChatDB) open() (*sql.DB, error) {
	dsn := "file:" + (&url.URL{Path: c.Path}).EscapedPath() + "?mode=ro&_pragma=busy_timeout(2000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var one int
	if err := db.QueryRow("SELECT 1 FROM message LIMIT 1").Scan(&one); err != nil && err != sql.ErrNoRows {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Readable reports whether this process can open and query chat.db.
func (c ChatDB) Readable() error {
	db, err := c.open()
	if err != nil {
		return err
	}
	return db.Close()
}

// HasHandle reports whether there is an iMessage conversation with handle on
// this Mac (Baton ignores SMS). It looks up that one handle and reads nothing
// else.
func (c ChatDB) HasHandle(handle string) (bool, error) {
	db, err := c.open()
	if err != nil {
		return false, err
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM handle WHERE id = ? AND service = 'iMessage'", handle).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// decodeAttributedBody pulls the plain string out of a typedstream
// attributedBody blob: it follows the "NSString" class marker, after 5 bytes,
// as a length-prefixed UTF-8 string (1 byte, or 0x81 + uint16 LE, or 0x82 +
// uint32 LE).
func decodeAttributedBody(blob []byte) string {
	i := bytes.Index(blob, []byte("NSString"))
	if i < 0 {
		return ""
	}
	rest := blob[i+len("NSString"):]
	if len(rest) <= 5 {
		return ""
	}
	rest = rest[5:]
	var n, start int
	switch rest[0] {
	case 0x81:
		if len(rest) < 3 {
			return ""
		}
		n, start = int(binary.LittleEndian.Uint16(rest[1:3])), 3
	case 0x82:
		if len(rest) < 5 {
			return ""
		}
		n, start = int(binary.LittleEndian.Uint32(rest[1:5])), 5
	default:
		n, start = int(rest[0]), 1
	}
	end := start + n
	if end > len(rest) || end < start {
		end = len(rest)
	}
	return strings.ToValidUTF8(string(rest[start:end]), "�")
}

// cleanText strips the attachment placeholder (U+FFFC) and whitespace;
// empty becomes nil.
func cleanText(s string) *string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "￼", ""))
	if s == "" {
		return nil
	}
	return &s
}

// Incoming is one new message from the agent.
type Incoming struct {
	RowID    int64
	Handle   string // which handle sent it
	Text     *string
	Reaction bool     // a tapback, not a message
	Files    []string // attachments present on disk
}

// Watcher reports new messages from the agent's handles, starting at the
// newest message.ROWID that existed when it started: history is never read.
type Watcher struct {
	DB      ChatDB
	Handles []string
	MaxWait time.Duration    // how long to wait for an attachment to finish downloading (15 s)
	Now     func() time.Time // for tests

	started    bool
	last       int64
	waitingRow int64
	waitSince  time.Time
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// Start records MAX(message.ROWID) as the starting point.
func (w *Watcher) Start() error {
	db, err := w.DB.open()
	if err != nil {
		return err
	}
	defer db.Close()
	var mx int64
	if err := db.QueryRow("SELECT COALESCE(MAX(ROWID), 0) FROM message").Scan(&mx); err != nil {
		return err
	}
	w.last, w.started = mx, true
	return nil
}

type msgRow struct {
	rowid  int64
	handle string
	text   sql.NullString
	body   []byte
	assoc  int64
}

// Poll returns the agent's messages newer than the last one reported, oldest
// first. A message whose attachment is still downloading holds back itself
// and everything after it until the file exists or MaxWait passes.
func (w *Watcher) Poll() ([]Incoming, error) {
	if !w.started {
		if err := w.Start(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if len(w.Handles) == 0 {
		return nil, nil
	}
	db, err := w.DB.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	args := []any{}
	for _, h := range w.Handles {
		args = append(args, h)
	}
	args = append(args, w.last)
	// Only iMessage: an SMS (or RCS) from the same number has its own handle
	// row, and an SMS sender is easy to spoof, so it must never count as the
	// agent.
	rows, err := db.Query(`SELECT m.ROWID, h.id, m.text, m.attributedBody, COALESCE(m.associated_message_type, 0)
		FROM message m JOIN handle h ON h.ROWID = m.handle_id
		WHERE h.id IN (?`+strings.Repeat(", ?", len(w.Handles)-1)+`)
			AND h.service = 'iMessage' AND m.service = 'iMessage'
			AND m.is_from_me = 0 AND m.ROWID > ?
		ORDER BY m.ROWID`, args...)
	if err != nil {
		return nil, err
	}
	var batch []msgRow
	for rows.Next() {
		var r msgRow
		if err := rows.Scan(&r.rowid, &r.handle, &r.text, &r.body, &r.assoc); err != nil {
			rows.Close()
			return nil, err
		}
		batch = append(batch, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var out []Incoming
	for _, r := range batch {
		msg := Incoming{RowID: r.rowid, Handle: r.handle}
		text := r.text.String
		if !r.text.Valid || text == "" {
			text = decodeAttributedBody(r.body)
		}
		if r.assoc != 0 {
			msg.Reaction = true
			msg.Text = cleanText(text)
			out = append(out, msg)
			w.last = r.rowid
			continue
		}
		atts, err := attachments(db, r.rowid)
		if err != nil {
			return out, err
		}
		var present []string
		missing := false
		for _, p := range atts {
			if _, err := os.Stat(p); err == nil {
				present = append(present, p)
			} else {
				missing = true
			}
		}
		if missing {
			if w.waitingRow != r.rowid {
				w.waitingRow, w.waitSince = r.rowid, w.now()
			}
			if w.now().Sub(w.waitSince) < w.MaxWait {
				break // still downloading: try again next poll, keep order
			}
		}
		msg.Files = present
		msg.Text = cleanText(text)
		out = append(out, msg)
		w.last = r.rowid
	}
	return out, nil
}

func attachments(db *sql.DB, rowid int64) ([]string, error) {
	rows, err := db.Query(`SELECT a.filename
		FROM message_attachment_join j JOIN attachment a ON a.ROWID = j.attachment_id
		WHERE j.message_id = ?`, rowid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name sql.NullString
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if name.Valid && name.String != "" {
			out = append(out, expandHome(name.String))
		}
	}
	return out, rows.Err()
}

// Run polls until ctx is done, handing each message to emit. Read errors are
// logged once per distinct error and retried.
func (w *Watcher) Run(ctx context.Context, interval time.Duration, emit func(context.Context, Incoming) error, logf func(string, ...any)) {
	lastErr := ""
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		batch, err := w.Poll()
		if err != nil {
			if err.Error() != lastErr {
				logf("can't read Messages, retrying: %v", err)
				lastErr = err.Error()
			}
		} else {
			if lastErr != "" {
				logf("reading Messages again")
			}
			lastErr = ""
		}
		for _, m := range batch {
			if emit(ctx, m) != nil {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
