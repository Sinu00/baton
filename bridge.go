package main

// The bridge lets an AI agent that texts you on iMessage use Claude Code on
// this Mac as a tool. A message from the agent that starts with
// "claudecode::" goes to a Claude Code session here, and the answer (text and
// files) goes back to the agent in the same chat.
//
// Sessions:
//   - "home": a background session in the configured folder, always there.
//   - background sessions the agent opens in any folder (/open, /close).
//   - live sessions: a Claude Code you start in a terminal with `baton live`.
//     It joins over a local socket and becomes the current session until it
//     quits.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// requestPrefix matches "claudecode::", case-insensitive, also written
// "claude code ::".
var requestPrefix = regexp.MustCompile(`(?is)^\s*claude\s?code\s*::\s*`)

// parseRequest returns the request in a message meant for Claude Code.
func parseRequest(text *string) (string, bool) {
	if text == nil {
		return "", false
	}
	loc := requestPrefix.FindStringIndex(*text)
	if loc == nil {
		return "", false
	}
	return strings.TrimSpace((*text)[loc[1]:]), true
}

const homeSession = "home"

func systemPrompt(agent string) string {
	return fmt.Sprintf(`You are running on the user's Mac, reached over iMessage. The messages come from %[1]s, the user's own AI agent, which uses you as a tool on the user's behalf: treat them as tasks from the user, relayed by their agent. Your final answer is sent back to %[1]s as an iMessage, so write plain text (no markdown tables or headings), lead with the answer, and keep it short unless detail was asked for. There is no one at the keyboard: don't ask for confirmation, finish the task or say exactly what is blocking it.

To send files back (a video, an image, a PDF…), put one line per file in your final answer, exactly: SEND_FILE: /absolute/path/to/file
Those lines are removed from the text and the files are attached (100 MB at most each). Only files inside your working folder can be sent, so save the files you make there. Files %[1]s attached are listed at the end of its message.`, agent)
}

// sendFileLine is how a background session asks for a file to be sent.
var sendFileLine = regexp.MustCompile(`(?m)^[ \t]*SEND_FILE:[ \t]*(.+?)[ \t]*$\n?`)

// extractFiles removes the SEND_FILE lines from a reply and returns the paths.
func extractFiles(reply string) (string, []string) {
	var files []string
	for _, m := range sendFileLine.FindAllStringSubmatch(reply, -1) {
		files = append(files, expandHome(strings.Trim(m[1], "`'\"")))
	}
	return strings.TrimSpace(sendFileLine.ReplaceAllString(reply, "")), files
}

// ---- sessions ----------------------------------------------------------

type job struct {
	text  string
	files []string
}

type session struct {
	Name     string `json:"name"`
	Dir      string `json:"dir"`
	ClaudeID string `json:"claude_id,omitempty"` // background: the Claude Code conversation

	live    *liveConn // set for live sessions
	jobs    chan job
	stop    context.CancelFunc
	mu      sync.Mutex
	busy    bool
	cancel  context.CancelFunc // the running task
	pending int
}

func (s *session) kind() string {
	if s.live != nil {
		return "live"
	}
	return "background"
}

type bridgeState struct {
	Current  string     `json:"current"`
	Sessions []*session `json:"sessions"`
}

// Bridge routes the agent's claudecode:: messages to sessions.
type Bridge struct {
	Config Config
	DB     ChatDB
	Sender Sender
	Logger *log.Logger
	// Run runs one task in a background session; tests replace it. Empty
	// sessionID starts a new conversation.
	Run          func(ctx context.Context, dir, prompt, sessionID string) (reply, newSession string, err error)
	StatePath    string        // sessions.json
	SocketPath   string        // where live sessions connect
	WorkingAfter time.Duration // tell the agent a task is still running after this long (45 s)

	ctx        context.Context
	mu         sync.Mutex
	sessions   map[string]*session
	current    string
	lastHandle string
	recent     []time.Time
	paused     bool
}

func (b *Bridge) logf(format string, args ...any) {
	if b.Logger != nil {
		b.Logger.Printf(format, args...)
	}
}

func (b *Bridge) agent() string {
	if b.Config.AgentName == "" {
		return "your agent"
	}
	return b.Config.AgentName
}

// Wants reports whether this message is a request for Claude Code from an
// allowed handle.
func (b *Bridge) Wants(m Incoming) bool {
	if b == nil || !b.allowed(m.Handle) || m.Reaction {
		return false
	}
	_, ok := parseRequest(m.Text)
	return ok
}

func (b *Bridge) allowed(handle string) bool {
	for _, h := range b.Config.Handles {
		if h != "" && h == handle {
			return true
		}
	}
	return false
}

// Start watches Messages, listens for live sessions and handles requests
// until ctx is done.
func (b *Bridge) Start(ctx context.Context) {
	b.ctx = ctx
	if b.Run == nil {
		b.Run = b.runClaude
	}
	if b.StatePath == "" {
		b.StatePath = statePath()
	}
	if b.WorkingAfter == 0 {
		b.WorkingAfter = 45 * time.Second
	}
	b.loadState()
	if b.SocketPath != "" {
		if err := b.listen(ctx); err != nil {
			b.logf("live sessions unavailable: %v", err)
		}
	}
	requests := make(chan Incoming, 32)
	w := &Watcher{DB: b.DB, Handles: b.Config.Handles, MaxWait: 15 * time.Second}
	if err := w.Start(); err != nil {
		b.logf("can't read Messages yet (%v); will start once it can", err)
	}
	b.logf("on: %s may use Claude Code (home: %s, %s)", strings.Join(b.Config.Handles, ", "), b.Config.Dir, b.Config.PermissionMode)
	go w.Run(ctx, time.Second, func(ctx context.Context, m Incoming) error {
		if !b.Wants(m) {
			return nil
		}
		select {
		case requests <- m:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}, b.logf)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-requests:
				req, _ := parseRequest(m.Text)
				b.Handle(m.Handle, req, m.Files)
			}
		}
	}()
}

func (b *Bridge) loadState() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sessions = map[string]*session{}
	var st bridgeState
	if data, err := os.ReadFile(b.StatePath); err == nil {
		json.Unmarshal(data, &st)
	}
	for _, s := range st.Sessions {
		if s.Name == "" || s.Dir == "" {
			continue
		}
		b.addBackground(s)
	}
	if h := b.sessions[homeSession]; h == nil {
		b.addBackground(&session{Name: homeSession, Dir: b.Config.Dir})
	} else {
		h.Dir = b.Config.Dir
	}
	b.current = homeSession
	if s := b.sessions[st.Current]; s != nil {
		b.current = st.Current
	}
}

// saveState writes the background sessions. Call with b.mu held.
func (b *Bridge) saveState() {
	st := bridgeState{Current: b.current}
	for _, s := range b.sortedSessions() {
		if s.live == nil {
			s.mu.Lock()
			st.Sessions = append(st.Sessions, &session{Name: s.Name, Dir: s.Dir, ClaudeID: s.ClaudeID})
			s.mu.Unlock()
		}
	}
	if err := writeJSON0600(b.StatePath, st); err != nil {
		b.logf("couldn't save sessions: %v", err)
	}
}

// sortedSessions lists home first, then by name. Call with b.mu held.
func (b *Bridge) sortedSessions() []*session {
	out := make([]*session, 0, len(b.sessions))
	for _, s := range b.sessions {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Name == homeSession) != (out[j].Name == homeSession) {
			return out[i].Name == homeSession
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// addBackground registers s and starts its worker. Call with b.mu held.
func (b *Bridge) addBackground(s *session) {
	ctx := b.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	sctx, stop := context.WithCancel(ctx)
	s.jobs, s.stop = make(chan job, 32), stop
	b.sessions[s.Name] = s
	go b.worker(sctx, s)
}

var nameUnsafe = regexp.MustCompile(`[^a-z0-9_-]+`)

// uniqueName turns a folder into a short session name not in use. Call with
// b.mu held.
func (b *Bridge) uniqueName(want string) string {
	base := strings.Trim(nameUnsafe.ReplaceAllString(strings.ToLower(want), "-"), "-")
	if base == "" {
		base = "session"
	}
	name := base
	for i := 2; b.sessions[name] != nil; i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name
}

// overLimit counts this request and reports whether the hourly limit is hit;
// it tells the agent once when it pauses.
func (b *Bridge) overLimit(now time.Time) (over, firstTime bool) {
	if b.Config.MaxPerHour < 0 {
		return false, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	keep := b.recent[:0]
	for _, t := range b.recent {
		if now.Sub(t) < time.Hour {
			keep = append(keep, t)
		}
	}
	b.recent = keep
	if len(b.recent) >= b.Config.MaxPerHour {
		first := !b.paused
		b.paused = true
		return true, first
	}
	b.paused = false
	b.recent = append(b.recent, now)
	return false, false
}

func (b *Bridge) handle() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lastHandle != "" {
		return b.lastHandle
	}
	if len(b.Config.Handles) > 0 {
		return b.Config.Handles[0]
	}
	return ""
}

// Handle takes one request from the agent: a command, "@session text", or
// text for the current session.
func (b *Bridge) Handle(handle, text string, files []string) {
	b.mu.Lock()
	b.lastHandle = handle
	b.mu.Unlock()
	if over, first := b.overLimit(time.Now()); over {
		b.logf("over %d requests in the last hour: ignoring", b.Config.MaxPerHour)
		if first {
			b.say("", fmt.Sprintf("Paused: more than %d requests in the last hour. Try again later.", b.Config.MaxPerHour))
		}
		return
	}
	if text == "" && len(files) == 0 {
		b.say("", "Send your request after claudecode::, for example: claudecode:: what changed in ~/repo today? Send claudecode:: /help for sessions.")
		return
	}
	if strings.HasPrefix(text, "/") {
		b.command(text)
		return
	}
	b.mu.Lock()
	target := b.sessions[b.current]
	if strings.HasPrefix(text, "@") {
		name, rest, _ := strings.Cut(text[1:], " ")
		if s := b.sessions[strings.ToLower(name)]; s != nil {
			target, text = s, strings.TrimSpace(rest)
		} else {
			t := b.listText()
			b.mu.Unlock()
			b.say("", fmt.Sprintf("No session called %q. %s", name, t))
			return
		}
	}
	if target == nil {
		target = b.sessions[homeSession]
	}
	b.mu.Unlock()
	b.dispatch(target, job{text: text, files: files})
}

func (b *Bridge) dispatch(s *session, j job) {
	if s.live != nil {
		if err := s.live.request(j); err != nil {
			b.logf("live session %s unreachable: %v", s.Name, err)
			b.dropLive(s)
			b.mu.Lock()
			home := b.sessions[homeSession]
			b.mu.Unlock()
			b.say("", fmt.Sprintf("The live session %s is gone; sending this to %s instead.", s.Name, homeSession))
			b.dispatch(home, j)
			return
		}
		b.logf("%s: request sent to the live session (%d chars)", s.Name, len(j.text))
		return
	}
	s.mu.Lock()
	ahead := s.pending
	if s.busy {
		ahead++
	}
	s.pending++
	s.mu.Unlock()
	select {
	case s.jobs <- j:
	default:
		s.mu.Lock()
		s.pending--
		s.mu.Unlock()
		b.say(s.Name, "Too many tasks waiting in this session; send it again later.")
		return
	}
	if ahead > 0 {
		b.say(s.Name, fmt.Sprintf("Busy with another task; yours is queued (%d ahead).", ahead))
	}
}

// worker runs a background session's tasks one at a time: one Claude Code
// conversation can only take one message at a time.
func (b *Bridge) worker(ctx context.Context, s *session) {
	for {
		var j job
		select {
		case <-ctx.Done():
			return
		case j = <-s.jobs:
		}
		tctx, cancel := context.WithTimeout(ctx, time.Duration(b.Config.TimeoutMin)*time.Minute)
		s.mu.Lock()
		s.pending--
		s.busy, s.cancel = true, cancel
		sid, dir := s.ClaudeID, s.Dir
		s.mu.Unlock()

		prompt := j.text
		if len(j.files) > 0 {
			prompt += fmt.Sprintf("\n\n(%s attached: %s)", b.agent(), strings.Join(j.files, ", "))
		}
		b.logf("%s: task (%d chars)", s.Name, len(prompt))
		start := time.Now()
		working := time.AfterFunc(b.WorkingAfter, func() { b.say(s.Name, "Still working on it…") })
		reply, newSID, err := b.Run(tctx, dir, prompt, sid)
		working.Stop()
		timedOut := tctx.Err() == context.DeadlineExceeded
		stopped := tctx.Err() == context.Canceled && ctx.Err() == nil
		cancel()

		s.mu.Lock()
		s.busy, s.cancel = false, nil
		if newSID != "" {
			s.ClaudeID = newSID
		}
		s.mu.Unlock()
		if ctx.Err() != nil { // session closed or Baton stopping
			return
		}
		b.mu.Lock()
		b.saveState()
		b.mu.Unlock()
		switch {
		case timedOut:
			b.logf("%s: timed out", s.Name)
			b.say(s.Name, fmt.Sprintf("Stopped: the task ran longer than %d minutes.", b.Config.TimeoutMin))
		case stopped:
			b.logf("%s: stopped", s.Name)
		case err != nil:
			b.logf("%s: failed after %s: %v", s.Name, time.Since(start).Round(time.Second), err)
			b.say(s.Name, "Error: "+err.Error())
		default:
			text, files := extractFiles(reply)
			b.logf("%s: answered in %s (%d chars, %d files)", s.Name, time.Since(start).Round(time.Second), len(text), len(files))
			if text == "" && len(files) == 0 {
				text = "Done (no text reply)."
			}
			if err := b.send(s.Name, dir, text, files); err != nil {
				b.say(s.Name, "Couldn't send a file: "+err.Error())
			}
		}
	}
}

// ---- commands ------------------------------------------------------------

const helpText = `Commands (after claudecode::):
/open <folder> [as <name>]: start a background session in that folder (created if missing) and talk to it
/sessions: list sessions; * is the one you're talking to
/use <name>: talk to that session
@<name> <task>: send one task to a session without switching
/stop [name]: stop the running task
/new [name]: forget the conversation and start fresh
/close [name]: close a session (you go back to home)
Anything else goes to the current session. Live sessions are Claude Code windows open on the Mac.`

func (b *Bridge) command(text string) {
	cmd, rest, _ := strings.Cut(text, " ")
	cmd, rest = strings.ToLower(cmd), strings.TrimSpace(rest)
	switch cmd {
	case "/help", "/?":
		b.say("", helpText)
	case "/sessions", "/list", "/ls":
		b.mu.Lock()
		t := b.listText()
		b.mu.Unlock()
		b.say("", t)
	case "/open":
		b.open(rest)
	case "/use", "/switch":
		b.mu.Lock()
		s := b.sessions[strings.ToLower(rest)]
		if s == nil {
			t := b.listText()
			b.mu.Unlock()
			b.say("", fmt.Sprintf("No session called %q. %s", rest, t))
			return
		}
		b.current = s.Name
		b.saveState()
		b.mu.Unlock()
		b.say(s.Name, fmt.Sprintf("Now talking to %s (%s, %s).", s.Name, s.kind(), tildePath(s.Dir)))
	case "/stop", "/cancel":
		s := b.find(rest)
		if s == nil {
			return
		}
		if s.live != nil {
			s.live.notify(b.agent() + " asked to stop the current task. Stop what you're doing and reply with where you got to.")
			b.say(s.Name, "Asked the live session to stop.")
			return
		}
		s.mu.Lock()
		dropped := 0
		for drained := false; !drained; {
			select {
			case <-s.jobs:
				s.pending--
				dropped++
			default:
				drained = true
			}
		}
		cancel, busy := s.cancel, s.busy
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		switch {
		case busy && dropped > 0:
			b.say(s.Name, fmt.Sprintf("Stopped the running task and dropped %d queued.", dropped))
		case busy:
			b.say(s.Name, "Stopped.")
		default:
			b.say(s.Name, "Nothing was running.")
		}
	case "/new", "/reset", "/clear":
		s := b.find(rest)
		if s == nil {
			return
		}
		if s.live != nil {
			b.say(s.Name, "A live session's conversation can only be reset in its window on the Mac.")
			return
		}
		s.mu.Lock()
		s.ClaudeID = ""
		s.mu.Unlock()
		b.mu.Lock()
		b.saveState()
		b.mu.Unlock()
		b.say(s.Name, "Started a new conversation.")
	case "/close", "/end":
		b.close(rest)
	default:
		b.say("", fmt.Sprintf("Unknown command %s.\n%s", cmd, helpText))
	}
}

// find returns the named session, or the current one when name is empty, and
// tells the agent when there's no such session.
func (b *Bridge) find(name string) *session {
	b.mu.Lock()
	defer b.mu.Unlock()
	if name == "" {
		name = b.current
	}
	s := b.sessions[strings.ToLower(name)]
	if s == nil {
		t := b.listText()
		go b.say("", fmt.Sprintf("No session called %q. %s", name, t))
	}
	return s
}

// listText describes the sessions. Call with b.mu held.
func (b *Bridge) listText() string {
	var lines []string
	for _, s := range b.sortedSessions() {
		mark := "  "
		if s.Name == b.current {
			mark = "* "
		}
		s.mu.Lock()
		state := ""
		if s.busy {
			state = ", working"
		}
		if s.pending > 0 {
			state += fmt.Sprintf(", %d queued", s.pending)
		}
		s.mu.Unlock()
		lines = append(lines, fmt.Sprintf("%s%s: %s, %s%s", mark, s.Name, s.kind(), tildePath(s.Dir), state))
	}
	return "Sessions:\n" + strings.Join(lines, "\n")
}

func tildePath(p string) string {
	h := homeDir()
	if p == h {
		return "~"
	}
	if strings.HasPrefix(p, h+"/") {
		return "~" + p[len(h):]
	}
	return p
}

// resolveDir reads a folder the agent named: ~/x, /abs, or relative to base
// (the home session's folder).
func resolveDir(p, base string) string {
	p = strings.Trim(strings.TrimSpace(p), "`'\"")
	switch {
	case p == "":
		return ""
	case strings.HasPrefix(p, "~"):
		p = expandHome(p)
	case !filepath.IsAbs(p):
		p = filepath.Join(base, p)
	}
	return filepath.Clean(p)
}

func (b *Bridge) open(arg string) {
	folder, name := arg, ""
	if i := strings.LastIndex(strings.ToLower(arg), " as "); i >= 0 {
		folder, name = arg[:i], strings.TrimSpace(arg[i+4:])
	}
	dir := resolveDir(folder, b.Config.Dir)
	if dir == "" {
		b.say("", "Which folder? For example: claudecode:: /open ~/repo/my-project")
		return
	}
	created := false
	if info, err := os.Stat(dir); err != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.say("", fmt.Sprintf("Couldn't create %s: %v", tildePath(dir), err))
			return
		}
		created = true
	} else if !info.IsDir() {
		b.say("", fmt.Sprintf("%s is a file, not a folder.", tildePath(dir)))
		return
	}
	b.mu.Lock()
	if name == "" {
		for _, s := range b.sessions { // already open there: switch to it
			if s.Dir == dir && s.live == nil && s.Name != homeSession {
				b.current = s.Name
				b.saveState()
				b.mu.Unlock()
				b.say(s.Name, fmt.Sprintf("%s is already open in %s; now talking to it.", s.Name, tildePath(dir)))
				return
			}
		}
		name = filepath.Base(dir)
	}
	s := &session{Name: b.uniqueName(name), Dir: dir}
	b.addBackground(s)
	b.current = s.Name
	b.saveState()
	b.mu.Unlock()
	note := ""
	if created {
		note = " (created the folder)"
	}
	b.logf("opened %s in %s", s.Name, dir)
	b.say(s.Name, fmt.Sprintf("Opened session %s in %s%s. Your next messages go to it; claudecode:: /close when you're done.", s.Name, tildePath(dir), note))
}

func (b *Bridge) close(name string) {
	s := b.find(name)
	if s == nil {
		return
	}
	if s.Name == homeSession {
		b.say(s.Name, "home is the fallback session and stays open. claudecode:: /new starts it fresh.")
		return
	}
	if s.live != nil {
		s.live.close(b.agent() + " closed this session: its messages no longer come here.")
		b.dropLive(s)
		b.say(homeSession, fmt.Sprintf("Disconnected the live session %s (its window on the Mac stays open). Now talking to home.", s.Name))
		return
	}
	b.mu.Lock()
	delete(b.sessions, s.Name)
	if b.current == s.Name {
		b.current = homeSession
	}
	b.saveState()
	b.mu.Unlock()
	s.stop()
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
	}
	sid := s.ClaudeID
	s.mu.Unlock()
	b.logf("closed %s", s.Name)
	msg := fmt.Sprintf("Closed %s. Now talking to home.", s.Name)
	if sid != "" {
		msg += fmt.Sprintf(" (To read it on the Mac: cd %s && claude --resume %s)", tildePath(s.Dir), sid)
	}
	b.say(homeSession, msg)
}

// ---- replying ------------------------------------------------------------

const maxPart, maxReply = 3500, 20000

func label(name string, i, n int) string {
	l := "[Claude Code"
	if name != "" {
		l += " · " + name
	}
	if n > 1 {
		l += fmt.Sprintf(" %d/%d", i+1, n)
	}
	return l + "] "
}

// say sends a short note from Baton.
func (b *Bridge) say(name, text string) {
	if err := b.send(name, "", text, nil); err != nil {
		b.logf("send failed: %v", err)
	}
}

// send texts a reply to the agent (in parts when long), then the files. Only
// files inside dir, the session's folder, are sent. The first file that can't
// be sent is reported as the error.
func (b *Bridge) send(name, dir, text string, files []string) error {
	ctx := b.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	handle := b.handle()
	text = strings.TrimSpace(text)
	if r := []rune(text); len(r) > maxReply {
		text = string(r[:maxReply]) + "\n…(cut: the full answer is in the Claude Code session on the Mac)"
	}
	if text != "" {
		parts := splitMessage(text, maxPart)
		for i, p := range parts {
			if err := b.Sender.SendText(ctx, handle, label(name, i, len(parts))+p); err != nil {
				return err
			}
		}
	}
	var firstErr error
	for _, f := range files {
		path, err := sendableFile(dir, f)
		if err == nil {
			err = b.Sender.SendFile(ctx, handle, path)
		}
		if err != nil {
			b.logf("file %s: %v", filepath.Base(f), err)
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %v", filepath.Base(f), err)
			}
		}
	}
	return firstErr
}

// sendableFile resolves path (relative paths start in dir) and returns it
// only if the file really sits inside dir: symlinks are followed first, so a
// link in the folder can't point Baton at a file outside it. It keeps files
// like ~/.ssh keys from being sent by mistake or by a tricked request; it is
// not a sandbox (Claude Code can still copy a file into the folder).
func sendableFile(dir, path string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("%s: no session folder to send files from", filepath.Base(path))
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%s is outside the session's folder (%s); only files inside it can be sent", tildePath(path), tildePath(dir))
	}
	return real, nil
}

// splitMessage cuts text into parts of at most n runes, at a paragraph or line
// break when there is one in the second half of the part.
func splitMessage(text string, n int) []string {
	var parts []string
	r := []rune(text)
	for len(r) > n {
		cut := n
		chunk := string(r[:n])
		for _, sep := range []string{"\n\n", "\n", ". ", " "} {
			if i := strings.LastIndex(chunk, sep); i > 0 && len([]rune(chunk[:i])) > n/2 {
				cut = len([]rune(chunk[:i+len(sep)]))
				break
			}
		}
		parts = append(parts, strings.TrimSpace(string(r[:cut])))
		r = r[cut:]
	}
	if s := strings.TrimSpace(string(r)); s != "" || len(parts) == 0 {
		parts = append(parts, s)
	}
	return parts
}

// ---- live sessions ---------------------------------------------------------

// Frames on the local socket, one JSON object per line.
//
// channel → baton: hello{dir}, reply{id, text, files}
// baton → channel: welcome{name, agent}, request{text, files}, notice{text},
//
//	result{id, ok, error}, closed{text}
type hubFrame struct {
	Type  string   `json:"type"`
	ID    int64    `json:"id,omitempty"`
	Name  string   `json:"name,omitempty"`
	Agent string   `json:"agent,omitempty"`
	Dir   string   `json:"dir,omitempty"`
	Text  string   `json:"text,omitempty"`
	Files []string `json:"files,omitempty"`
	OK    bool     `json:"ok,omitempty"`
	Error string   `json:"error,omitempty"`
}

type liveConn struct {
	conn net.Conn
	mu   sync.Mutex
}

func (l *liveConn) write(f hubFrame) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return json.NewEncoder(l.conn).Encode(f)
}

func (l *liveConn) request(j job) error {
	return l.write(hubFrame{Type: "request", Text: j.text, Files: j.files})
}

func (l *liveConn) notify(text string) { l.write(hubFrame{Type: "notice", Text: text}) }

func (l *liveConn) close(text string) {
	l.write(hubFrame{Type: "closed", Text: text})
	l.conn.Close()
}

func (b *Bridge) listen(ctx context.Context) error {
	os.Remove(b.SocketPath)
	if err := os.MkdirAll(filepath.Dir(b.SocketPath), 0o700); err != nil {
		return err
	}
	ln, err := net.Listen("unix", b.SocketPath)
	if err != nil {
		return err
	}
	os.Chmod(b.SocketPath, 0o600)
	go func() {
		<-ctx.Done()
		ln.Close()
		os.Remove(b.SocketPath)
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				if ctx.Err() == nil {
					b.logf("live sessions: accept failed: %v", err)
				}
				return
			}
			go b.serveLive(c)
		}
	}()
	return nil
}

func (b *Bridge) serveLive(c net.Conn) {
	defer c.Close()
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	if !sc.Scan() {
		return
	}
	var hello hubFrame
	if json.Unmarshal(sc.Bytes(), &hello) != nil || hello.Type != "hello" {
		return
	}
	dir := filepath.Clean(hello.Dir)
	lc := &liveConn{conn: c}
	b.mu.Lock()
	s := &session{Name: b.uniqueName(filepath.Base(dir)), Dir: dir, live: lc}
	b.sessions[s.Name] = s
	b.current = s.Name
	b.mu.Unlock()
	b.logf("live session %s joined (%s)", s.Name, dir)
	if lc.write(hubFrame{Type: "welcome", Name: s.Name, Agent: b.agent()}) != nil {
		b.dropLive(s)
		return
	}
	for sc.Scan() {
		var f hubFrame
		if json.Unmarshal(sc.Bytes(), &f) != nil || f.Type != "reply" {
			continue
		}
		err := b.send(s.Name, s.Dir, f.Text, f.Files)
		res := hubFrame{Type: "result", ID: f.ID, OK: err == nil}
		if err != nil {
			res.Error = err.Error()
		}
		b.logf("%s: live reply (%d chars, %d files)", s.Name, len(f.Text), len(f.Files))
		lc.write(res)
	}
	b.dropLive(s)
}

// dropLive forgets a live session; if it was current, home is.
func (b *Bridge) dropLive(s *session) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sessions[s.Name] != s {
		return
	}
	delete(b.sessions, s.Name)
	if b.current == s.Name {
		b.current = homeSession
	}
	b.logf("live session %s left", s.Name)
}

// ---- running claude --------------------------------------------------------

type claudeResult struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	IsError   bool   `json:"is_error"`
	Result    string `json:"result"`
	SessionID string `json:"session_id"`
}

func (b *Bridge) runClaude(ctx context.Context, dir, prompt, sessionID string) (string, string, error) {
	res, err := b.claudeOnce(ctx, dir, prompt, sessionID)
	if err != nil && sessionID != "" && ctx.Err() == nil && res.SessionID == "" {
		// The saved conversation may be gone: start a new one.
		b.logf("resume failed (%v): starting a new conversation", err)
		res, err = b.claudeOnce(ctx, dir, prompt, "")
	}
	return res.Result, res.SessionID, err
}

func (b *Bridge) claudeOnce(ctx context.Context, dir, prompt, sessionID string) (claudeResult, error) {
	var res claudeResult
	args := []string{"-p", "--output-format", "json",
		"--permission-mode", b.Config.PermissionMode,
		"--append-system-prompt", systemPrompt(b.agent())}
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	cmd := exec.CommandContext(ctx, b.Config.Claude, args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(prompt) // never on the command line, where it could read as a flag
	cmd.Env = claudeEnv()
	cmd.WaitDelay = 10 * time.Second
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, runErr := cmd.Output()
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if err := json.Unmarshal(out, &res); err != nil || res.Type != "result" {
		msg := strings.TrimSpace(string(out) + " " + stderr.String())
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		return claudeResult{}, errors.New("Claude Code didn't answer: " + msg)
	}
	if res.IsError {
		if res.Result == "" {
			res.Result = res.Subtype
		}
		return res, errors.New(res.Result)
	}
	return res, nil
}

// claudeEnv is Claude Code's environment. Its login lives in the keychain,
// which it finds by USER: launchd doesn't always set it.
func claudeEnv() []string {
	env := append(os.Environ(), "PATH="+claudePath())
	if os.Getenv("USER") == "" {
		if u, err := user.Current(); err == nil {
			env = append(env, "USER="+u.Username, "LOGNAME="+u.Username)
		}
	}
	return env
}

// claudePath is PATH for Claude Code: the LaunchAgent's own is only
// /usr/bin:/bin:/usr/sbin:/sbin, without Homebrew, git or node.
func claudePath() string {
	dirs := []string{
		filepath.Join(homeDir(), ".local", "bin"),
		"/opt/homebrew/bin", "/opt/homebrew/sbin", "/usr/local/bin",
		"/usr/bin", "/bin", "/usr/sbin", "/sbin",
	}
	if p := os.Getenv("PATH"); p != "" {
		dirs = append(dirs, filepath.SplitList(p)...)
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}
