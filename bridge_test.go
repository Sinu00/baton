package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func sp(s string) *string { return &s }

type fakeSender struct {
	mu    sync.Mutex
	texts []string
	fail  error
}

func (s *fakeSender) SendText(_ context.Context, handle, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.texts = append(s.texts, handle+"|"+text)
	return s.fail
}

func (s *fakeSender) SendFile(_ context.Context, handle, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.texts = append(s.texts, handle+"|file:"+path)
	return s.fail
}

func TestParseRequest(t *testing.T) {
	for in, want := range map[string]string{
		"claudecode:: list my repos":    "list my repos",
		"  ClaudeCode::what time is it": "what time is it",
		"claude code :: hi\nthere":      "hi\nthere",
		"claudecode::":                  "",
	} {
		got, ok := parseRequest(sp(in))
		if !ok || got != want {
			t.Errorf("%q: got %q %v, want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"hello", "ask claudecode:: later", "claudecode: one colon", "📞 claudecode:: no"} {
		if _, ok := parseRequest(sp(in)); ok {
			t.Errorf("%q matched", in)
		}
	}
	if _, ok := parseRequest(nil); ok {
		t.Error("nil matched")
	}
}

func TestBridgeWants(t *testing.T) {
	b := &Bridge{Config: Config{Handles: []string{agentHandle}}}
	if !b.Wants(Incoming{Handle: agentHandle, Text: sp("claudecode:: hi")}) {
		t.Error("agent's request not taken")
	}
	if b.Wants(Incoming{Handle: "+15550000000", Text: sp("claudecode:: hi")}) {
		t.Error("someone else's request taken")
	}
	if b.Wants(Incoming{Handle: agentHandle, Text: sp("just chatting")}) {
		t.Error("ordinary message taken")
	}
	if b.Wants(Incoming{Handle: agentHandle, Text: sp("claudecode:: hi"), Reaction: true}) {
		t.Error("tapback taken")
	}
	var nilBridge *Bridge
	if nilBridge.Wants(Incoming{Handle: agentHandle, Text: sp("claudecode:: hi")}) {
		t.Error("nil bridge took a message")
	}
}

func TestSplitMessage(t *testing.T) {
	if got := splitMessage("short", 100); len(got) != 1 || got[0] != "short" {
		t.Fatalf("short: %q", got)
	}
	text := strings.Repeat("word ", 50) + "\n\n" + strings.Repeat("more ", 50)
	parts := splitMessage(text, 300)
	if len(parts) != 2 || strings.Contains(parts[0], "more") {
		t.Fatalf("want a cut at the paragraph, got %d parts: %q", len(parts), parts)
	}
	long := strings.Repeat("é", 1000) // no break anywhere: hard cuts, whole runes
	parts = splitMessage(long, 300)
	if len(parts) != 4 || strings.Join(parts, "") != long {
		t.Fatalf("hard cut: %d parts", len(parts))
	}
}

func TestExtractFiles(t *testing.T) {
	t.Setenv("HOME", "/Users/me")
	text, files := extractFiles("Rendered it.\nSEND_FILE: /tmp/out.mp4\n  SEND_FILE: `~/Movies/b.png`\nEnjoy")
	if text != "Rendered it.\nEnjoy" {
		t.Errorf("text %q", text)
	}
	if strings.Join(files, ",") != "/tmp/out.mp4,/Users/me/Movies/b.png" {
		t.Errorf("files %q", files)
	}
}

// ---- helpers ---------------------------------------------------------------

type runCall struct{ dir, prompt, sid string }

type fakeClaude struct {
	mu    sync.Mutex
	calls []runCall
	reply func(c runCall) string
	steps []progressEvent // reported before the run blocks or answers
	fresh bool            // pretend the resume failed
	block chan struct{}   // when set, runs wait for it (or for cancel)
}

func (f *fakeClaude) run(ctx context.Context, spec runSpec) (runResult, error) {
	c := runCall{spec.Dir, spec.Prompt, spec.SessionID}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	block, steps := f.block, f.steps
	f.mu.Unlock()
	for _, ev := range steps {
		if spec.Progress != nil {
			spec.Progress(ev)
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return runResult{}, ctx.Err()
		}
	}
	reply := "answer to " + spec.Prompt
	if f.reply != nil {
		reply = f.reply(c)
	}
	sid := spec.SessionID
	if sid == "" || f.fresh {
		sid = "sid-" + filepath.Base(spec.Dir)
	}
	return runResult{Reply: reply, SessionID: sid, Fresh: f.fresh}, nil
}

func (f *fakeClaude) callList() []runCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]runCall(nil), f.calls...)
}

func newTestBridge(t *testing.T, claude *fakeClaude) (*Bridge, *fakeSender, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	sender := &fakeSender{}
	b := &Bridge{
		Config:       Config{Handles: []string{agentHandle}, AgentName: "Instinct", Dir: home, TimeoutMin: 5, MaxPerHour: 100},
		Sender:       sender,
		Run:          claude.run,
		StatePath:    filepath.Join(home, ".baton", "sessions.json"),
		WorkingAfter: time.Hour,
	}
	return b, sender, home
}

// startNoWatch starts the bridge's sessions (and socket) without watching
// chat.db: tests call Handle directly.
func startNoWatch(t *testing.T, b *Bridge) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b.ctx = ctx
	b.loadState()
	if b.SocketPath != "" {
		if err := b.listen(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// waitSent waits until the sender has n messages and returns them.
func waitSent(t *testing.T, s *fakeSender, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		got := append([]string(nil), s.texts...)
		s.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("want %d messages, got %d:\n%s", n, len(got), strings.Join(got, "\n"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// withoutQueued drops the "queued" notes, which depend on timing.
func withoutQueued(msgs []string) []string {
	var out []string
	for _, m := range msgs {
		if !strings.Contains(m, "⏳ QUEUED") {
			out = append(out, m)
		}
	}
	return out
}

func last(msgs []string) string { return strings.TrimPrefix(msgs[len(msgs)-1], agentHandle+"|") }

// ---- sessions ----------------------------------------------------------

func TestBridgeSessions(t *testing.T) {
	claude := &fakeClaude{}
	b, sender, home := newTestBridge(t, claude)
	startNoWatch(t, b)

	b.Handle(agentHandle, "hello", nil)
	if got := last(waitSent(t, sender, 1)); got != "[Claude Code · home] ✅ DONE · #1 “hello”\nanswer to hello" {
		t.Fatalf("home reply %q", got)
	}

	b.Handle(agentHandle, "/create repo/yt-video-skill", nil)
	got := last(waitSent(t, sender, 2))
	proj := filepath.Join(home, "repo", "yt-video-skill")
	if !strings.HasPrefix(got, "[Claude Code · yt-video-skill] 📁 Created a new, empty folder ~/repo/yt-video-skill and opened session yt-video-skill in it.") {
		t.Fatalf("create: %q", got)
	}
	if info, err := os.Stat(proj); err != nil || !info.IsDir() {
		t.Fatal("folder not created")
	}

	b.Handle(agentHandle, "make the video", nil)
	if got := last(waitSent(t, sender, 3)); got != "[Claude Code · yt-video-skill] ✅ DONE · #2 “make the video”\nanswer to make the video" {
		t.Fatalf("project reply %q", got)
	}
	b.Handle(agentHandle, "@home what's up", nil)
	waitSent(t, sender, 4)
	b.Handle(agentHandle, "and now?", nil)
	waitSent(t, sender, 5)

	calls := claude.callList()
	want := []runCall{
		{home, "hello", ""},
		{proj, "make the video", ""},
		{home, "what's up", "sid-" + filepath.Base(home)},
		{proj, "and now?", "sid-yt-video-skill"},
	}
	if len(calls) != len(want) {
		t.Fatalf("calls %+v", calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("call %d: %+v, want %+v", i, calls[i], want[i])
		}
	}

	b.Handle(agentHandle, "/sessions", nil)
	if got := last(waitSent(t, sender, 6)); !strings.Contains(got, "  home: background, ~") || !strings.Contains(got, "* yt-video-skill: background, ~/repo/yt-video-skill") {
		t.Fatalf("sessions: %q", got)
	}

	// Reopening the same folder switches to it instead of making a second one.
	b.Handle(agentHandle, "/use home", nil)
	waitSent(t, sender, 7)
	b.Handle(agentHandle, "/open ~/repo/yt-video-skill", nil)
	if got := last(waitSent(t, sender, 8)); !strings.Contains(got, "already open") {
		t.Fatalf("reopen: %q", got)
	}

	// State survives a restart of the relay.
	b2, _, _ := newTestBridge(t, claude)
	b2.StatePath, b2.Config.Dir = b.StatePath, home
	b2.loadState()
	if b2.current != "yt-video-skill" || b2.sessions["yt-video-skill"].ClaudeID != "sid-yt-video-skill" {
		t.Fatalf("after restart: current %q, %+v", b2.current, b2.sessions["yt-video-skill"])
	}

	b.Handle(agentHandle, "/close", nil)
	if got := last(waitSent(t, sender, 9)); !strings.HasPrefix(got, "[Claude Code · home] Closed yt-video-skill. Now talking to home.") || !strings.Contains(got, "claude --resume sid-yt-video-skill") {
		t.Fatalf("close: %q", got)
	}
	b.Handle(agentHandle, "/close home", nil)
	if got := last(waitSent(t, sender, 10)); !strings.Contains(got, "stays open") {
		t.Fatalf("close home: %q", got)
	}
	b.Handle(agentHandle, "@nope hi", nil)
	if got := last(waitSent(t, sender, 11)); !strings.Contains(got, `No session called "nope"`) {
		t.Fatalf("unknown session: %q", got)
	}
}

func TestBridgeSendsFiles(t *testing.T) {
	var video string
	claude := &fakeClaude{reply: func(runCall) string { return "Here it is.\nSEND_FILE: " + video }}
	b, sender, home := newTestBridge(t, claude)
	video = filepath.Join(home, "out", "video.mp4")
	os.MkdirAll(filepath.Dir(video), 0o755)
	os.WriteFile(video, []byte("mp4"), 0o644)
	startNoWatch(t, b)
	b.Handle(agentHandle, "render", []string{"/att/photo.jpg"})
	got := waitSent(t, sender, 2)
	if got[0] != agentHandle+"|[Claude Code · home] ✅ DONE · #1 “render”\nHere it is." || got[1] != agentHandle+"|file:"+realPath(t, video) {
		t.Fatalf("sent %q", got)
	}
	if p := claude.callList()[0].prompt; p != "render\n\n(Instinct attached: /att/photo.jpg)" {
		t.Errorf("prompt %q", p)
	}
}

// realPath is p with symlinks resolved (on macOS the temp folder is under a
// /var → /private/var link).
func realPath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Only files inside the session's folder go out: not a file elsewhere, not
// one reached through a symlink or "..", even when Claude asks for it.
func TestBridgeRefusesFilesOutsideSession(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "id_rsa")
	os.WriteFile(secret, []byte("key"), 0o600)
	var reply string
	claude := &fakeClaude{reply: func(runCall) string { return reply }}
	b, sender, home := newTestBridge(t, claude)
	os.Symlink(secret, filepath.Join(home, "innocent.txt"))
	startNoWatch(t, b)

	for i, req := range []string{
		"SEND_FILE: " + secret,
		"SEND_FILE: " + filepath.Join(home, "innocent.txt"),
		"SEND_FILE: " + filepath.Join(home, "..", filepath.Base(outside), "id_rsa"),
	} {
		reply = "Done.\n" + req
		b.Handle(agentHandle, "send it", nil)
		got := waitSent(t, sender, 2*(i+1))
		if !strings.Contains(got[2*i+1], "couldn't send a file") || !strings.Contains(got[2*i+1], "outside the session's folder") {
			t.Fatalf("%s: sent %q", req, got)
		}
	}
	sender.mu.Lock()
	defer sender.mu.Unlock()
	for _, m := range sender.texts {
		if strings.Contains(m, "|file:") {
			t.Fatalf("a file outside the folder was sent: %q", m)
		}
	}
}

func TestSendableFile(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "sub", "a.png"), []byte("x"), 0o644)
	for _, p := range []string{filepath.Join(dir, "sub", "a.png"), "sub/a.png"} {
		if got, err := sendableFile(dir, p); err != nil || got != realPath(t, filepath.Join(dir, "sub", "a.png")) {
			t.Errorf("%s: %q %v", p, got, err)
		}
	}
	if _, err := sendableFile(dir, filepath.Join(dir, "missing.png")); err == nil {
		t.Error("missing file accepted")
	}
	if _, err := sendableFile("", filepath.Join(dir, "sub", "a.png")); err == nil {
		t.Error("no session folder, file accepted")
	}
}

func TestResolveDir(t *testing.T) {
	t.Setenv("HOME", "/Users/me")
	base := "/Users/me/repo"
	for in, want := range map[string]string{
		"my-app":         "/Users/me/repo/my-app",
		"~/projects/app": "/Users/me/projects/app",
		"/opt/x/":        "/opt/x",
		"":               "",
	} {
		if got := resolveDir(in, base); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestDefaultDirIsRepo(t *testing.T) {
	t.Setenv("HOME", "/Users/me")
	var c Config
	c.defaults()
	if c.Dir != "/Users/me/repo" {
		t.Errorf("default dir %q", c.Dir)
	}
}

func TestBridgeQueueAndStop(t *testing.T) {
	claude := &fakeClaude{block: make(chan struct{})}
	b, sender, _ := newTestBridge(t, claude)
	startNoWatch(t, b)
	b.Handle(agentHandle, "long one", nil)
	for len(claude.callList()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	b.Handle(agentHandle, "next", nil)
	got := last(waitSent(t, sender, 1))
	for _, want := range []string{"[Claude Code · home] ⏳ QUEUED · #2 “next” · number 1 in line in home.", "Running now: #1 “long one”, for ",
		"#2 starts after that finishes; #1 doesn't see it while it works.", "/cancel #2 drops it; /stop home stops everything in home."} {
		if !strings.Contains(got, want) {
			t.Fatalf("queue ack lacks %q: %q", want, got)
		}
	}
	b.Handle(agentHandle, "/stop", nil)
	got = strings.Join(waitSent(t, sender, 3), "\n")
	if !strings.Contains(got, "[Claude Code · home] Dropped queued #2.") || !strings.Contains(got, "[Claude Code · home] ⏹ STOPPED · #1 “long one”\nStopped after") {
		t.Fatalf("stop:\n%s", got)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(claude.callList()); n != 1 {
		t.Errorf("the queued task ran anyway (%d runs)", n)
	}
	sender.mu.Lock()
	n := len(sender.texts)
	sender.mu.Unlock()
	if n != 3 {
		t.Errorf("unexpected messages: %q", sender.texts)
	}
}

func TestBridgeRateLimit(t *testing.T) {
	b, sender, _ := newTestBridge(t, &fakeClaude{})
	b.Config.MaxPerHour = 2
	startNoWatch(t, b)
	for _, m := range []string{"one", "two", "three", "four"} {
		b.Handle(agentHandle, m, nil)
	}
	waitSent(t, sender, 4)
	time.Sleep(200 * time.Millisecond)
	sender.mu.Lock()
	got := strings.Join(withoutQueued(sender.texts), "\n")
	n := len(sender.texts)
	sender.mu.Unlock()
	// Every refused request is answered, not only the first.
	if !strings.Contains(got, "⛔ NOT RUN · “three”: Paused, more than 2 requests") || !strings.Contains(got, "⛔ NOT RUN · “four”: Paused, more than 2 requests") {
		t.Fatalf("sent %q", got)
	}
	// Over the limit, the commands that stop and inspect still work.
	b.Handle(agentHandle, "/status", nil)
	if got := last(waitSent(t, sender, n+1)); !strings.Contains(got, "Over the limit of 2 requests an hour") || !strings.Contains(got, "home · background") {
		t.Fatalf("status over the limit: %q", got)
	}
	b.Handle(agentHandle, "/stop", nil)
	if got := last(waitSent(t, sender, n+2)); !strings.Contains(got, "Nothing was running in home") {
		t.Fatalf("stop over the limit: %q", got)
	}
}

// ---- live sessions ---------------------------------------------------------

// mcpClient plays Claude Code's side of a channel.
type mcpClient struct {
	t      *testing.T
	in     io.WriteCloser
	events chan rpcMsg
}

func startChannel(t *testing.T, sock, dir string) *mcpClient {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &channelServer{out: outW, sockPath: sock, dir: dir, logf: t.Logf, waiters: map[int64]chan hubFrame{}}
	go s.hubLoop()
	go s.serve(inR)
	c := &mcpClient{t: t, in: inW, events: make(chan rpcMsg, 16)}
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			var m rpcMsg
			json.Unmarshal(sc.Bytes(), &m)
			c.events <- m
		}
	}()
	t.Cleanup(func() { inW.Close() })
	return c
}

func (c *mcpClient) send(v map[string]any) {
	v["jsonrpc"] = "2.0"
	b, _ := json.Marshal(v)
	c.in.Write(append(b, '\n'))
}

func (c *mcpClient) next() map[string]any {
	c.t.Helper()
	select {
	case m := <-c.events:
		b, _ := json.Marshal(m)
		var v map[string]any
		json.Unmarshal(b, &v)
		return v
	case <-time.After(5 * time.Second):
		c.t.Fatal("no message from the channel")
		return nil
	}
}

func shortSocket(t *testing.T) string {
	dir, err := os.MkdirTemp("/tmp", "baton")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "b.sock")
}

func TestLiveSession(t *testing.T) {
	claude := &fakeClaude{}
	b, sender, home := newTestBridge(t, claude)
	b.SocketPath = shortSocket(t)
	startNoWatch(t, b)

	proj := filepath.Join(home, "repo", "app")
	os.MkdirAll(proj, 0o755)
	c := startChannel(t, b.SocketPath, proj)

	c.send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2026-07-28"}})
	init := c.next()
	res := init["result"].(map[string]any)
	if res["protocolVersion"] != "2025-11-25" {
		t.Errorf("protocol %v", res["protocolVersion"])
	}
	caps := res["capabilities"].(map[string]any)
	if _, ok := caps["experimental"].(map[string]any)["claude/channel"]; !ok {
		t.Fatalf("no claude/channel capability: %v", caps)
	}
	c.send(map[string]any{"method": "notifications/initialized"})
	c.send(map[string]any{"id": 2, "method": "tools/list"})
	if tools := c.next()["result"].(map[string]any)["tools"].([]any); tools[0].(map[string]any)["name"] != "reply" {
		t.Fatalf("tools %v", tools)
	}

	// Wait until the session has joined and become current.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b.mu.Lock()
		cur := b.current
		b.mu.Unlock()
		if cur == "app" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("live session never joined (current %q)", cur)
		}
	}

	b.Handle(agentHandle, "fix the tests", []string{"/att/log.txt"})
	ev := c.next()
	if ev["method"] != "notifications/claude/channel" {
		t.Fatalf("event %v", ev)
	}
	params := ev["params"].(map[string]any)
	meta := params["meta"].(map[string]any)
	if params["content"] != "fix the tests" || meta["session"] != "app" || meta["from"] != "agent" || meta["file_path"] != "/att/log.txt" || meta["task"] != "1" {
		t.Fatalf("params %v", params)
	}
	if got := last(waitSent(t, sender, 1)); !strings.HasPrefix(got, "[Claude Code · app] 📨 #1 “fix the tests” handed to the live session app") {
		t.Fatalf("live ack: %q", got)
	}

	report := filepath.Join(proj, "report.html")
	os.WriteFile(report, []byte("<p>ok</p>"), 0o644)
	c.send(map[string]any{"id": 3, "method": "tools/call", "params": map[string]any{
		"name": "reply", "arguments": map[string]any{"text": "Fixed, 12 tests pass.", "files": []string{report}}}})
	r := c.next()
	if r["result"].(map[string]any)["isError"] == true {
		t.Fatalf("reply failed: %v", r)
	}
	got := waitSent(t, sender, 3)
	if got[1] != agentHandle+"|[Claude Code · app] Fixed, 12 tests pass." || got[2] != agentHandle+"|file:"+realPath(t, report) {
		t.Fatalf("sent %q", got)
	}
	if len(claude.callList()) != 0 {
		t.Error("a background run happened for a live session")
	}

	// Closing it from iMessage detaches it; messages go home again.
	b.Handle(agentHandle, "/close", nil)
	if got := last(waitSent(t, sender, 4)); !strings.Contains(got, "Disconnected the live session app") {
		t.Fatalf("close: %q", got)
	}
	if ev := c.next(); ev["params"].(map[string]any)["meta"].(map[string]any)["kind"] != "notice" {
		t.Fatalf("no closing notice: %v", ev)
	}
	b.Handle(agentHandle, "anyone there?", nil)
	if got := last(waitSent(t, sender, 5)); got != "[Claude Code · home] ✅ DONE · #2 “anyone there?”\nanswer to anyone there?" {
		t.Fatalf("after close: %q", got)
	}
}

// ---- end to end through chat.db --------------------------------------------

func TestBridgeEndToEnd(t *testing.T) {
	f := newFixture(t)
	claude := &fakeClaude{}
	b, sender, _ := newTestBridge(t, claude)
	b.DB = f.chatDB
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.Start(ctx)
	time.Sleep(100 * time.Millisecond)

	f.msg(f.agent, false, "not for claude", nil, 0)
	f.msg(f.other, false, "claudecode:: from a stranger", nil, 0)
	f.msg(f.agent, true, "claudecode:: sent by me", nil, 0)
	f.msg(f.agent, false, "claudecode:: first", nil, 0)
	f.msg(f.agent, false, nil, typedstream("ClaudeCode:: second"), 0)

	got := waitSent(t, sender, 2)
	time.Sleep(1500 * time.Millisecond) // nothing more should arrive
	sender.mu.Lock()
	got = withoutQueued(sender.texts)
	sender.mu.Unlock()
	want := []string{
		agentHandle + "|[Claude Code · home] ✅ DONE · #1 “first”\nanswer to first",
		agentHandle + "|[Claude Code · home] ✅ DONE · #2 “second”\nanswer to second",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sent:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
