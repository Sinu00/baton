package main

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// typedstream builds a minimal attributedBody blob around s.
func typedstream(s string) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x04, 0x0b})
	b.WriteString("streamtyped")
	b.Write([]byte{0x81, 0xe8, 0x03, 0x84, 0x01, 0x40, 0x84, 0x84, 0x84})
	b.WriteString("NSAttributedString")
	b.Write([]byte{0x00, 0x84, 0x84})
	b.WriteString("NSObject")
	b.Write([]byte{0x00, 0x85, 0x92, 0x84, 0x84, 0x84})
	b.WriteString("NSString")
	b.Write([]byte{0x01, 0x94, 0x84, 0x01, 0x2b})
	n := len(s)
	switch {
	case n < 0x80:
		b.WriteByte(byte(n))
	case n <= 0xffff:
		b.WriteByte(0x81)
		binary.Write(&b, binary.LittleEndian, uint16(n))
	default:
		b.WriteByte(0x82)
		binary.Write(&b, binary.LittleEndian, uint32(n))
	}
	b.WriteString(s)
	b.Write([]byte{0x86, 0x84, 0x02, 0x69, 0x49, 0x01})
	return b.Bytes()
}

func TestDecodeAttributedBody(t *testing.T) {
	long := strings.Repeat("héllo wörld ", 40) // > 255 bytes → 0x81 + uint16
	huge := strings.Repeat("x", 70000)         // > 65535 → 0x82 + uint32
	for name, s := range map[string]string{"short": "Hi there 👋", "0x81": long, "0x82": huge} {
		if got := decodeAttributedBody(typedstream(s)); got != s {
			t.Errorf("%s: got %d bytes, want %d", name, len(got), len(s))
		}
	}
	if got := decodeAttributedBody([]byte("no marker here")); got != "" {
		t.Errorf("no marker: got %q", got)
	}
	blob := typedstream(long)
	_ = decodeAttributedBody(blob[:bytes.Index(blob, []byte("NSString"))+15]) // truncated: no panic
}

// ---- fixture chat.db ------------------------------------------------------

const fixtureSchema = `
CREATE TABLE handle (ROWID INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL, service TEXT);
CREATE TABLE message (
	ROWID INTEGER PRIMARY KEY AUTOINCREMENT,
	text TEXT,
	attributedBody BLOB,
	handle_id INTEGER DEFAULT 0,
	is_from_me INTEGER DEFAULT 0,
	date INTEGER DEFAULT 0,
	associated_message_type INTEGER DEFAULT 0,
	service TEXT DEFAULT 'iMessage'
);
CREATE TABLE attachment (ROWID INTEGER PRIMARY KEY AUTOINCREMENT, filename TEXT, mime_type TEXT);
CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
`

const agentHandle = "+15555550100"

type fixture struct {
	t      *testing.T
	db     *sql.DB
	agent  int64
	other  int64
	dir    string
	chatDB ChatDB
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "chat.db")
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)") // WAL like the real chat.db
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(fixtureSchema); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, db: db, dir: dir, chatDB: ChatDB{Path: path}}
	f.agent = f.exec("INSERT INTO handle (id, service) VALUES (?, 'iMessage')", agentHandle)
	f.other = f.exec("INSERT INTO handle (id, service) VALUES ('someone@example.com', 'iMessage')")
	return f
}

func (f *fixture) exec(q string, args ...any) int64 {
	f.t.Helper()
	r, err := f.db.Exec(q, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	id, _ := r.LastInsertId()
	return id
}

// msg inserts a message; text may be nil (then body is used).
func (f *fixture) msg(handleID int64, fromMe bool, text any, body []byte, assoc int) int64 {
	me := 0
	if fromMe {
		me = 1
	}
	return f.exec(`INSERT INTO message (text, attributedBody, handle_id, is_from_me, associated_message_type)
		VALUES (?, ?, ?, ?, ?)`, text, body, handleID, me, assoc)
}

func (f *fixture) attach(msgID int64, filename string) {
	a := f.exec("INSERT INTO attachment (filename, mime_type) VALUES (?, '')", filename)
	f.exec("INSERT INTO message_attachment_join (message_id, attachment_id) VALUES (?, ?)", msgID, a)
}

func (f *fixture) watcher() *Watcher {
	f.t.Helper()
	w := &Watcher{DB: f.chatDB, Handles: []string{agentHandle}, MaxWait: 15 * time.Second}
	if err := w.Start(); err != nil {
		f.t.Fatal(err)
	}
	return w
}

func poll(t *testing.T, w *Watcher) []Incoming {
	t.Helper()
	got, err := w.Poll()
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func str(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func TestWatcherOnlyNewRows(t *testing.T) {
	f := newFixture(t)
	f.msg(f.agent, false, "old one", nil, 0)
	w := f.watcher()
	if got := poll(t, w); len(got) != 0 {
		t.Fatalf("history replayed: %d messages", len(got))
	}
	f.msg(f.other, false, "someone else", nil, 0)
	f.msg(f.agent, true, "from me", nil, 0)
	id := f.msg(f.agent, false, "new ￼ reply ", nil, 0)
	f.msg(f.agent, false, nil, typedstream("decoded body"), 0)
	f.msg(f.agent, false, "Liked “hi”", nil, 2001)

	got := poll(t, w)
	if len(got) != 4 {
		t.Fatalf("want 4 new messages, got %d", len(got))
	}
	if !got[0].FromMe || str(got[0].Text) != "from me" {
		t.Errorf("own message not marked: %+v", got[0])
	}
	if got[1].RowID != id || str(got[1].Text) != "new  reply" || got[1].FromMe || got[1].Replay {
		t.Errorf("first: %+v text %q", got[1], str(got[1].Text))
	}
	if str(got[2].Text) != "decoded body" || got[2].Reaction {
		t.Errorf("second: %+v", got[2])
	}
	if !got[3].Reaction {
		t.Errorf("tapback not marked: %+v", got[3])
	}
	if got := poll(t, w); len(got) != 0 {
		t.Fatalf("repeated: %d", len(got))
	}
}

// An SMS from the agent's number has its own handle row (same id, service
// "SMS"). SMS senders can be spoofed, so those messages must never come
// through, even with the prefix.
func TestWatcherIgnoresSMS(t *testing.T) {
	f := newFixture(t)
	sms := f.exec("INSERT INTO handle (id, service) VALUES (?, 'SMS')", agentHandle)
	w := f.watcher()
	f.msg(sms, false, "claudecode:: spoofed over SMS", nil, 0)
	smsOnIMessageHandle := f.msg(f.agent, false, "claudecode:: odd row", nil, 0)
	f.exec("UPDATE message SET service = 'SMS' WHERE ROWID = ?", smsOnIMessageHandle)
	real := f.msg(f.agent, false, "claudecode:: real", nil, 0)

	got := poll(t, w)
	if len(got) != 1 || got[0].RowID != real {
		t.Fatalf("want only the iMessage, got %+v", got)
	}
}

func TestWatcherWaitsForAttachment(t *testing.T) {
	f := newFixture(t)
	t.Setenv("HOME", f.dir)
	now := time.Now()
	w := f.watcher()
	w.Now = func() time.Time { return now }

	id := f.msg(f.agent, false, "claudecode:: look at this", nil, 0)
	f.attach(id, "~/Attachments/photo.jpg")
	after := f.msg(f.agent, false, "after the photo", nil, 0)
	if got := poll(t, w); len(got) != 0 {
		t.Fatalf("delivered before the file exists: %+v", got)
	}
	os.MkdirAll(filepath.Join(f.dir, "Attachments"), 0o755)
	os.WriteFile(filepath.Join(f.dir, "Attachments", "photo.jpg"), []byte("jpg"), 0o644)
	got := poll(t, w)
	if len(got) != 2 || got[0].RowID != id || got[1].RowID != after {
		t.Fatalf("got %+v", got)
	}
	if len(got[0].Files) != 1 || got[0].Files[0] != filepath.Join(f.dir, "Attachments", "photo.jpg") {
		t.Errorf("files %q", got[0].Files)
	}

	// A file that never arrives holds things up for MaxWait only.
	id = f.msg(f.agent, false, "see attached", nil, 0)
	f.attach(id, filepath.Join(f.dir, "never.pdf"))
	if got := poll(t, w); len(got) != 0 {
		t.Fatal("delivered too early")
	}
	now = now.Add(16 * time.Second)
	if got := poll(t, w); len(got) != 1 || len(got[0].Files) != 0 || str(got[0].Text) != "see attached" {
		t.Fatalf("after timeout: %+v", got)
	}
}

func TestHasHandle(t *testing.T) {
	f := newFixture(t)
	if ok, err := f.chatDB.HasHandle(agentHandle); !ok || err != nil {
		t.Errorf("agent: %v %v", ok, err)
	}
	if ok, _ := f.chatDB.HasHandle("+15550000000"); ok {
		t.Error("unknown handle found")
	}
	f.exec("INSERT INTO handle (id, service) VALUES ('+15551112222', 'SMS')")
	if ok, _ := f.chatDB.HasHandle("+15551112222"); ok {
		t.Error("an SMS-only conversation counted")
	}
}
