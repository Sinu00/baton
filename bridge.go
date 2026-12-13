package main

// The bridge lets an AI agent that texts you on iMessage use Claude Code on
// this Mac as a tool. A message from the agent that starts with
// "claudecode::" goes to a Claude Code session here, and the answer (text and
// files) goes back to the agent in the same chat.
//
// Sessions:
//   - "home": a background session in the configured folder, always there.
//   - background sessions the agent opens in other folders (/open, /close).
//   - live sessions: a Claude Code you start in a terminal with `baton live`.
//     It joins over a local socket and becomes the current session until it
//     quits.
//
// Every task gets a number (#12). Background sessions run their tasks one at
// a time, send progress while they work, and answer with a tagged first line:
// ✅ DONE, ❌ FAILED, ❓ NEEDS INPUT, ⏹ STOPPED or ⏱ TIMED OUT.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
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
	return fmt.Sprintf(`You are running on the user's Mac, reached over iMessage. The messages come from %[1]s, the user's own AI agent, which uses you as a tool on the user's behalf: treat them as tasks from the user, relayed by their agent. Your final answer is sent back to %[1]s as an iMessage, so write plain text (no markdown tables or headings), lead with the answer, and keep it short unless detail was asked for.

Nobody is at the keyboard, but %[1]s reads your answer and can reply. If you need a decision you can't sensibly make yourself (missing information, a real choice between alternatives, or something destructive the task didn't clearly ask for), don't guess: stop, ask one clear question, and end with STATUS: needs_input. The answer arrives as the next message in this same conversation. Otherwise finish the task, or say exactly what is blocking it.

End your final answer with exactly one line: STATUS: done, STATUS: failed or STATUS: needs_input. That line is removed and shown to %[1]s as a tag.

On tasks that take more than a minute, before each main step write one short line on its own: PROGRESS: <what you're doing now>, for example PROGRESS: step 2 of 4, running the build. Those lines are sent to %[1]s as live updates.

Some actions need the Mac owner's approval. Reading anywhere and writing inside your working folder never do. The first write to a folder outside it asks once, and once approved, that folder stays open to this session. A few always ask: rm -rf outside your folder, git push --force, sudo, ~/.ssh and other credentials, curl or wget piped to a shell, publishing packages, and anything that spends money or sends data out. The tool call waits while Baton asks them. If one is refused, don't try another way around it: finish what you can and say what was blocked.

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

var statusLine = regexp.MustCompile(`(?mi)^[ \t*_]*STATUS:[ \t*_]*(done|failed|needs[ _-]?input)[ \t.*_]*$\n?`)
var progressLines = regexp.MustCompile(`(?m)^[ \t]*PROGRESS:.*$\n?`)

const (
	tagDone     = "✅ DONE"
	tagFailed   = "❌ FAILED"
	tagNeeds    = "❓ NEEDS INPUT"
	tagStopped  = "⏹ STOPPED"
	tagTimedOut = "⏱ TIMED OUT"
)

// extractStatus removes the STATUS: and PROGRESS: lines from a reply and
// returns the tag (✅ DONE when Claude didn't say).
func extractStatus(reply string) (string, string) {
	tag := tagDone
	if m := statusLine.FindAllStringSubmatch(reply, -1); len(m) > 0 {
		switch s := strings.ToLower(m[len(m)-1][1]); {
		case s == "failed":
			tag = tagFailed
		case strings.HasPrefix(s, "needs"):
			tag = tagNeeds
		}
	}
	reply = statusLine.ReplaceAllString(reply, "")
	reply = progressLines.ReplaceAllString(reply, "")
	return strings.TrimSpace(reply), tag
}

// ---- sessions and tasks -------------------------------------------------------

type job struct {
	ID      int      `json:"id"`
	Text    string   `json:"text"`
	Files   []string `json:"files,omitempty"`
	Session string   `json:"session"`
	State   string   `json:"state,omitempty"` // in sessions.json: running or queued
}

// snippet is the start of the task, for replies: “make the video…”
func (j *job) snippet() string {
	t := strings.TrimSpace(j.Text)
	if i := strings.IndexByte(t, '\n'); i >= 0 {
		t = t[:i]
	}
	if t == "" {
		t = "(files)"
	}
	return "“" + shorten(t, 40) + "”"
}

func tagLine(tag string, j *job) string { return fmt.Sprintf("%s · #%d %s", tag, j.ID, j.snippet()) }

type step struct {
	at   time.Time
	text string
}

const maxQueue = 32

type session struct {
	Name     string `json:"name"`
	Dir      string `json:"dir"`
	ClaudeID string `json:"claude_id,omitempty"` // background: the Claude Code conversation

	live *liveConn // set for live sessions
	stop context.CancelFunc
	wake chan struct{}

	mu       sync.Mutex
	queue    []*job
	running  *job
	cancel   context.CancelFunc // the running task
	started  time.Time
	steps    []step // recent actions, newest last
	stepN    int    // how many steps were recorded, ever
	note     string // the running task's latest PROGRESS line
	waiting  string // an approval the running task waits for
	liveSent *job   // the last task handed to a live session
}

func (s *session) kind() string {
	if s.live != nil {
		return "live"
	}
	return "background"
}

// record notes what Claude is doing. Call without s.mu.
func (s *session) record(ev progressEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev.Note != "" {
		s.note = ev.Note
	}
	if ev.Step != "" {
		if n := len(s.steps); n > 0 && s.steps[n-1].text == ev.Step {
			return
		}
		s.steps = append(s.steps, step{time.Now(), ev.Step})
		if len(s.steps) > 20 {
			s.steps = s.steps[len(s.steps)-20:]
		}
		s.stepN++
	}
}

// recentSteps is the last n actions, newest last. Call with s.mu held.
func (s *session) recentSteps(n int) []string { return s.stepsSince(0, n) }

// stepsSince is the last n actions recorded after the step count was since
// (the start of a task), newest last. Call with s.mu held.
func (s *session) stepsSince(since, n int) []string {
	n = min(n, s.stepN-since, len(s.steps))
	var out []string
	for i := len(s.steps) - n; i < len(s.steps); i++ {
		out = append(out, s.steps[i].text)
	}
	return out
}

type bridgeState struct {
	Current  string     `json:"current"`
	Sessions []*session `json:"sessions"`
	NextTask int        `json:"next_task,omitempty"`
	Paused   bool       `json:"paused,omitempty"` // by the owner ("baton stop")
	Tasks    []*job     `json:"tasks,omitempty"`  // unfinished tasks, to report after a restart
}

// Bridge routes the agent's claudecode:: messages to sessions.
type Bridge struct {
	Config Config
	DB     ChatDB
	Sender Sender
	Logger *log.Logger
	// Run runs one task in a background session; tests replace it.
	Run           func(ctx context.Context, spec runSpec) (runResult, error)
	StatePath     string        // sessions.json
	CursorPath    string        // cursor.json: the last message read, to pick up after a restart
	SocketPath    string        // where live sessions and the approval gate connect
	GateCommand   string        // this binary, run as `<GateCommand> gate` by Claude Code's hook; empty: no approvals
	WorkingAfter  time.Duration // first progress update after this long (45 s)
	ProgressEvery time.Duration // then at most this often (60 s)

	ctx         context.Context
	mu          sync.Mutex
	sessions    map[string]*session
	current     string
	lastHandle  string
	recent      []time.Time
	paused      bool // over the hourly limit
	ownerPaused bool // stopped by the owner
	nextTask    int
	approvals   map[string]*approval
	grants      map[string][]string // by session: folders outside its own the owner let it write to
	lost        []*job              // unfinished when Baton last stopped
	missed      []string            // requests sent while off, too long ago to run
	picked      int                 // requests sent while off, picked up
	missedTimer *time.Timer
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
	if b == nil || m.FromMe || !b.allowed(m.Handle) || m.Reaction {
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

func (b *Bridge) defaults() {
	if b.Run == nil {
		b.Run = b.runClaude
	}
	if b.StatePath == "" {
		b.StatePath = statePath()
	}
	if b.WorkingAfter == 0 {
		b.WorkingAfter = 45 * time.Second
	}
	if b.ProgressEvery == 0 {
		b.ProgressEvery = 60 * time.Second
	}
}

// Start watches Messages, listens for live sessions and the approval gate,
// and handles requests until ctx is done.
func (b *Bridge) Start(ctx context.Context) {
	b.ctx = ctx
	b.defaults()
	if b.CursorPath == "" {
		b.CursorPath = cursorPath()
	}
	b.loadState()
	if b.SocketPath != "" {
		if err := b.listen(ctx); err != nil {
			b.logf("live sessions and approvals unavailable: %v", err)
		}
	}
	requests := make(chan Incoming, 64)
	w := &Watcher{DB: b.DB, Handles: b.Config.Handles, MaxWait: 15 * time.Second, Cursor: b.loadCursor()}
	w.OnAdvance = b.saveCursor
	if err := w.Start(); err != nil {
		b.logf("can't read Messages yet (%v); will start once it can", err)
	}
	b.logf("on: %s may use Claude Code (home: %s, %s, approvals %s)", strings.Join(b.Config.Handles, ", "), b.Config.Dir, b.Config.PermissionMode, b.Config.Approvals)
	go w.Run(ctx, time.Second, func(ctx context.Context, m Incoming) error {
		if m.FromMe {
			if m.Reaction || m.Text == nil || !isOwnerCommand(*m.Text) {
				return nil
			}
		} else if !b.Wants(m) {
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
				b.handleIncoming(m)
			}
		}
	}()
	b.reportLost()
}

// handleIncoming takes one message the watcher let through.
func (b *Bridge) handleIncoming(m Incoming) {
	if m.FromMe {
		b.handleOwner(*m.Text, m.Replay)
		return
	}
	req, _ := parseRequest(m.Text)
	if m.Stale {
		b.noteMissed(req, false)
		return
	}
	if m.Replay {
		b.noteMissed(req, true)
	}
	if m.Missing > 0 {
		b.say("", fmt.Sprintf("⚠️ %d attached file(s) didn't finish downloading, so Claude Code won't get them. Send them again if it needs them.", m.Missing))
		if !strings.HasPrefix(req, "/") {
			req += fmt.Sprintf("\n\n(%d file(s) %s attached didn't download.)", m.Missing, b.agent())
		}
	}
	b.Handle(m.Handle, req, m.Files)
}

func (b *Bridge) loadCursor() int64 {
	var c struct {
		RowID int64 `json:"rowid"`
	}
	if data, err := os.ReadFile(b.CursorPath); err == nil {
		json.Unmarshal(data, &c)
	}
	return c.RowID
}

func (b *Bridge) saveCursor(rowid int64) {
	if err := writeJSON0600(b.CursorPath, map[string]int64{"rowid": rowid}); err != nil {
		b.logf("couldn't save the message cursor: %v", err)
	}
}

// noteMissed collects requests sent while Baton was off; one message about
// them goes out a moment later.
func (b *Bridge) noteMissed(req string, picked bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if picked {
		b.picked++
	} else {
		b.missed = append(b.missed, (&job{Text: req}).snippet())
	}
	if b.missedTimer == nil {
		b.missedTimer = time.AfterFunc(2*time.Second, b.flushMissed)
	}
}

func (b *Bridge) flushMissed() {
	b.mu.Lock()
	missed, picked := b.missed, b.picked
	b.missed, b.picked, b.missedTimer = nil, 0, nil
	b.mu.Unlock()
	var parts []string
	if picked > 0 {
		parts = append(parts, fmt.Sprintf("↻ Baton was off for a while; picked up %d request(s) sent meanwhile.", picked))
	}
	if len(missed) > 0 {
		parts = append(parts, fmt.Sprintf("↻ While Baton was off, %d request(s) were sent more than 10 minutes ago. They did not run; send them again if they're still needed:\n%s",
			len(missed), "• "+strings.Join(missed, "\n• ")))
	}
	if len(parts) > 0 {
		b.say("", strings.Join(parts, "\n"))
	}
}

// reportLost tells the agent which tasks didn't finish when Baton last
// stopped. They don't run again by themselves.
func (b *Bridge) reportLost() {
	b.mu.Lock()
	lost := b.lost
	b.lost = nil
	b.mu.Unlock()
	if len(lost) == 0 {
		return
	}
	var lines []string
	for _, j := range lost {
		was := "was queued"
		if j.State == "running" {
			was = "was running"
		}
		lines = append(lines, fmt.Sprintf("• #%d %s (%s in %s)", j.ID, j.snippet(), was, j.Session))
	}
	b.say("", "↻ Baton restarted, and these tasks didn't finish. They won't run again by themselves; send them again if they're still needed:\n"+strings.Join(lines, "\n"))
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
	b.nextTask = st.NextTask
	b.ownerPaused = st.Paused
	b.lost = st.Tasks
	b.saveState() // the home folder may have changed, and the lost tasks are reported once
}

// saveState writes the sessions, the unfinished tasks and the pause. Call
// with b.mu held.
func (b *Bridge) saveState() {
	st := bridgeState{Current: b.current, NextTask: b.nextTask, Paused: b.ownerPaused}
	for _, s := range b.sortedSessions() {
		if s.live == nil {
			s.mu.Lock()
			st.Sessions = append(st.Sessions, &session{Name: s.Name, Dir: s.Dir, ClaudeID: s.ClaudeID})
			if s.running != nil {
				j := *s.running
				j.State = "running"
				st.Tasks = append(st.Tasks, &j)
			}
			for _, q := range s.queue {
				j := *q
				j.State = "queued"
				st.Tasks = append(st.Tasks, &j)
			}
			s.mu.Unlock()
		}
	}
	if err := writeJSON0600(b.StatePath, st); err != nil {
		b.logf("couldn't save sessions: %v", err)
	}
}

func (b *Bridge) save() {
	b.mu.Lock()
	b.saveState()
	b.mu.Unlock()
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
	s.wake, s.stop = make(chan struct{}, 1), stop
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
	b.pruneRecent(now)
	if len(b.recent) >= b.Config.MaxPerHour {
		first := !b.paused
		b.paused = true
		return true, first
	}
	b.paused = false
	b.recent = append(b.recent, now)
	return false, false
}

// pruneRecent forgets requests older than an hour. Call with b.mu held.
func (b *Bridge) pruneRecent(now time.Time) {
	keep := b.recent[:0]
	for _, t := range b.recent {
		if now.Sub(t) < time.Hour {
			keep = append(keep, t)
		}
	}
	b.recent = keep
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

// controlCommands work even over the hourly limit or while paused: they are
// how a runaway loop gets stopped and looked at.
var controlCommands = map[string]bool{"/stop": true, "/cancel": true, "/status": true, "/queue": true, "/help": true, "/?": true,
	"/sessions": true, "/list": true, "/ls": true, "/kill": true}

func isControl(text string) bool {
	cmd, _, _ := strings.Cut(text, " ")
	return controlCommands[strings.ToLower(cmd)]
}

// Handle takes one request from the agent: a command, "@session text", or
// text for the current session.
func (b *Bridge) Handle(handle, text string, files []string) {
	b.mu.Lock()
	b.lastHandle = handle
	ownerPaused := b.ownerPaused
	b.mu.Unlock()
	control := isControl(text)
	what := (&job{Text: text, Files: files}).snippet()
	if ownerPaused && !control {
		b.logf("paused by the owner: refusing a request")
		b.say("", fmt.Sprintf("⛔ NOT RUN · %s: Baton is paused by the Mac's owner, so nothing runs. It starts again when they text: baton start", what))
		return
	}
	if !control {
		if over, _ := b.overLimit(time.Now()); over {
			b.logf("over %d requests in the last hour: refusing", b.Config.MaxPerHour)
			b.say("", fmt.Sprintf("⛔ NOT RUN · %s: Paused, more than %d requests in the last hour. Send it again later. (/stop, /status and /queue still work.)", what, b.Config.MaxPerHour))
			return
		}
	}
	if text == "" && len(files) == 0 {
		b.say("", "Send your request after claudecode::, for example: claudecode:: what changed in ~/repo today? Send claudecode:: /help for sessions.")
		return
	}
	if strings.HasPrefix(text, "/") {
		b.command(text)
		return
	}
	if strings.HasPrefix(text, "@") {
		if folder, rest, ok := atFolder(text); ok {
			b.toFolder(folder, rest, files)
			return
		}
	}
	b.mu.Lock()
	target := b.sessions[b.current]
	if strings.HasPrefix(text, "@") {
		name, rest := cutWord(text[1:])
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
	b.nextTask++
	j := &job{ID: b.nextTask, Text: text, Files: files, Session: target.Name}
	b.mu.Unlock()
	b.dispatch(target, j)
}

// cutWord splits off the first word, at any white space.
func cutWord(s string) (string, string) {
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		return s[:i], strings.TrimSpace(s[i:])
	}
	return s, ""
}

// atFolder reads "@<folder> <task>": a folder rather than a session name
// when it has a / or starts with ~ (session names have neither). A folder
// with spaces goes in quotes.
func atFolder(text string) (folder, rest string, ok bool) {
	t := text[1:]
	if q := t[:min(1, len(t))]; q == `"` || q == "'" {
		if end := strings.Index(t[1:], q); end >= 0 {
			return t[1 : end+1], strings.TrimSpace(t[end+2:]), true
		}
	}
	folder, rest = cutWord(t)
	return folder, rest, strings.Contains(folder, "/") || strings.HasPrefix(folder, "~")
}

// sessionIn finds the session working in dir: a live one first, then a
// background one. Call with b.mu held.
func (b *Bridge) sessionIn(dir string) *session {
	var bg *session
	for _, s := range b.sortedSessions() {
		if s.Dir != dir {
			continue
		}
		if s.live != nil {
			return s
		}
		if bg == nil {
			bg = s
		}
	}
	return bg
}

// toFolder sends a task to the session in a folder, opening one there when
// there's none. A folder outside the home session's folder needs the owner's
// approval first, as /open does.
func (b *Bridge) toFolder(folder, text string, files []string) {
	dir := resolveDir(folder, b.Config.Dir)
	if text == "" && len(files) == 0 {
		b.say("", fmt.Sprintf("Send the task after the folder, for example: claudecode:: @%s what changed today?", tildePath(dir)))
		return
	}
	b.mu.Lock()
	s := b.sessionIn(dir)
	if s != nil {
		b.nextTask++
		j := &job{ID: b.nextTask, Text: text, Files: files, Session: s.Name}
		b.mu.Unlock()
		b.dispatch(s, j)
		return
	}
	b.mu.Unlock()
	what := (&job{Text: text, Files: files}).snippet()
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		msg := b.missingFolder(dir)
		if err == nil {
			msg = tildePath(dir) + " is a file, not a folder."
		}
		b.say("", fmt.Sprintf("⛔ NOT RUN · %s: %s", what, msg))
		return
	}
	run := func() {
		b.mu.Lock()
		s := b.sessionIn(dir)
		opened := s == nil
		if opened {
			s = &session{Name: b.uniqueName(filepath.Base(dir)), Dir: dir}
			b.addBackground(s)
			b.saveState()
		}
		b.nextTask++
		j := &job{ID: b.nextTask, Text: text, Files: files, Session: s.Name}
		b.mu.Unlock()
		if opened {
			b.logf("opened %s in %s for task %d", s.Name, dir, j.ID)
			b.say(s.Name, fmt.Sprintf("📂 No session was open in %s, so Baton opened %s there for #%d %s. @%s or @%s reaches it again; /kill %s ends it.",
				tildePath(dir), s.Name, j.ID, j.snippet(), s.Name, tildePath(dir), s.Name))
		}
		b.dispatch(s, j)
	}
	if b.Config.Approvals != approvalsOff && !within(dir, b.Config.Dir) {
		a := b.requestApproval("", 0, fmt.Sprintf("open a session in %s, outside %s, and run %s there", tildePath(dir), tildePath(b.Config.Dir), what),
			"Claude Code would work in that folder with full access")
		go func() {
			if <-a.done; a.ok {
				run()
			}
		}()
		return
	}
	run()
}

func (b *Bridge) dispatch(s *session, j *job) {
	if s.live != nil {
		if err := s.live.request(j); err != nil {
			b.logf("live session %s unreachable: %v", s.Name, err)
			b.dropLive(s)
			b.mu.Lock()
			home := b.sessions[homeSession]
			b.mu.Unlock()
			b.say("", fmt.Sprintf("The live session %s is gone; sending #%d to %s instead.", s.Name, j.ID, homeSession))
			j.Session = homeSession
			b.dispatch(home, j)
			return
		}
		s.mu.Lock()
		s.liveSent = j
		s.mu.Unlock()
		b.logf("%s: task %d sent to the live session (%d chars)", s.Name, j.ID, len(j.Text))
		b.say(s.Name, fmt.Sprintf("📨 #%d %s handed to the live session %s (a Claude Code window on the Mac). Its answer comes when it replies.", j.ID, j.snippet(), s.Name))
		return
	}
	s.mu.Lock()
	if len(s.queue) >= maxQueue {
		s.mu.Unlock()
		b.say(s.Name, fmt.Sprintf("⛔ NOT RUN · #%d %s: %d tasks are already waiting in %s, so it wasn't queued. Send it again later, or /queue to see them.", j.ID, j.snippet(), maxQueue, s.Name))
		return
	}
	s.queue = append(s.queue, j)
	ack := ""
	if s.running != nil || len(s.queue) > 1 {
		ack = b.queuedText(s, j)
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	b.save()
	if ack != "" {
		b.say(s.Name, ack)
	}
}

// queuedText acknowledges a task that has to wait: its place in line, what
// runs now, and that the running task won't see it. Call with s.mu held.
func (b *Bridge) queuedText(s *session, j *job) string {
	pos := len(s.queue)
	for i, q := range s.queue {
		if q == j {
			pos = i + 1
		}
	}
	msg := fmt.Sprintf("⏳ QUEUED · #%d %s · number %d in line in %s.", j.ID, j.snippet(), pos, s.Name)
	if r := s.running; r != nil {
		msg += fmt.Sprintf(" Running now: #%d %s, for %s", r.ID, r.snippet(), roundDur(time.Since(s.started)))
		if s.waiting != "" {
			msg += ", waiting for the owner's " + s.waiting
		}
		msg += fmt.Sprintf(". #%d starts after ", j.ID)
		if pos > 1 {
			msg += "the tasks ahead of it finish"
		} else {
			msg += "that finishes"
		}
		msg += fmt.Sprintf("; #%d doesn't see it while it works.", r.ID)
	}
	return msg + fmt.Sprintf(" /cancel #%d drops it; /stop %s stops everything in %s.", j.ID, s.Name, s.Name)
}

// worker runs a background session's tasks one at a time: one Claude Code
// conversation can only take one message at a time.
func (b *Bridge) worker(ctx context.Context, s *session) {
	for {
		s.mu.Lock()
		if len(s.queue) == 0 {
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-s.wake:
			}
			continue
		}
		j := s.queue[0]
		s.queue = s.queue[1:]
		tctx, cancel := context.WithTimeout(ctx, time.Duration(b.Config.TimeoutMin)*time.Minute)
		s.running, s.cancel, s.started, s.note, s.waiting = j, cancel, time.Now(), "", ""
		sid, dir, firstStep := s.ClaudeID, s.Dir, s.stepN
		s.mu.Unlock()
		b.save()

		prompt := j.Text
		if len(j.Files) > 0 {
			prompt += fmt.Sprintf("\n\n(%s attached: %s)", b.agent(), strings.Join(j.Files, ", "))
		}
		b.logf("%s: task %d (%d chars)", s.Name, j.ID, len(prompt))
		start := time.Now()
		stopProgress := b.startProgress(s, j, firstStep)
		res, err := b.Run(tctx, runSpec{Dir: dir, Prompt: prompt, SessionID: sid, Session: s.Name, Task: j.ID, Progress: s.record})
		stopProgress()
		timedOut := tctx.Err() == context.DeadlineExceeded
		stopped := tctx.Err() == context.Canceled && ctx.Err() == nil
		cancel()

		s.mu.Lock()
		s.running, s.cancel, s.waiting = nil, nil, ""
		if res.SessionID != "" {
			s.ClaudeID = res.SessionID
		}
		last := s.stepsSince(firstStep, 3)
		s.mu.Unlock()
		if ctx.Err() != nil { // session closed or Baton stopping: reported after a restart
			return
		}
		b.save()
		took := time.Since(start).Round(time.Second)
		lastSteps := ""
		if len(last) > 0 {
			lastSteps = "\nLast steps: " + strings.Join(last, "; ")
		}
		switch {
		case timedOut:
			b.logf("%s: task %d timed out", s.Name, j.ID)
			b.say(s.Name, fmt.Sprintf("%s\nStopped after %d minutes. Anything it started was stopped too.%s", tagLine(tagTimedOut, j), b.Config.TimeoutMin, lastSteps))
		case stopped:
			b.logf("%s: task %d stopped", s.Name, j.ID)
			b.say(s.Name, fmt.Sprintf("%s\nStopped after %s, with anything it started.%s", tagLine(tagStopped, j), took, lastSteps))
		case err != nil:
			b.logf("%s: task %d failed after %s: %v", s.Name, j.ID, took, err)
			b.say(s.Name, tagLine(tagFailed, j)+"\n"+err.Error())
		default:
			text, files := extractFiles(res.Reply)
			text, tag := extractStatus(text)
			b.logf("%s: task %d answered in %s (%d chars, %d files)", s.Name, j.ID, took, len(text), len(files))
			if text == "" && len(files) == 0 {
				text = "(no text reply)"
			}
			if res.Fresh {
				text = fmt.Sprintf("(Note: the earlier conversation in %s couldn't be resumed, so this ran in a new one without its memory.)\n%s", s.Name, text)
			}
			if err := b.send(s.Name, dir, tagLine(tag, j)+"\n"+text, files); err != nil {
				b.say(s.Name, fmt.Sprintf("⚠️ #%d: couldn't send a file: %v", j.ID, err))
			}
		}
	}
}

// startProgress sends progress updates while a task runs: the first after
// WorkingAfter, then every ProgressEvery when something changed (or every 5
// minutes regardless). The returned stop waits until no update is in flight.
func (b *Bridge) startProgress(s *session, j *job, firstStep int) (stop func()) {
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		t := time.NewTimer(b.WorkingAfter)
		defer t.Stop()
		lastN, lastNote, lastWait, lastAt := firstStep, "", "", time.Time{}
		for {
			select {
			case <-done:
				return
			case <-t.C:
			}
			s.mu.Lock()
			n, note, waiting, elapsed := s.stepN, s.note, s.waiting, time.Since(s.started)
			recent := s.stepsSince(firstStep, 2)
			s.mu.Unlock()
			if n != lastN || note != lastNote || waiting != lastWait || lastAt.IsZero() || time.Since(lastAt) >= 5*time.Minute {
				msg := fmt.Sprintf("⏳ WORKING · #%d · %s", j.ID, roundDur(elapsed))
				if note != "" {
					msg += "\n" + note
				}
				if waiting != "" {
					msg += "\n🔐 Waiting for the owner's " + waiting
				}
				if len(recent) > 0 && n != lastN {
					msg += "\nLately: " + strings.Join(recent, "; ")
				}
				select {
				case <-done:
					return
				default:
				}
				b.say(s.Name, msg)
				lastN, lastNote, lastWait, lastAt = n, note, waiting, time.Now()
			}
			t.Reset(b.ProgressEvery)
		}
	}()
	return func() {
		close(done)
		<-exited
	}
}

func roundDur(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
}

// ---- commands ------------------------------------------------------------

func (b *Bridge) helpText() string {
	return fmt.Sprintf(`Commands (after claudecode::):
/open <folder> [as <name>]: open a session in an existing folder and talk to it (relative paths start in %[1]s)
/create <folder> [as <name>]: make a new, empty folder and open a session in it
/sessions: list sessions; * is the one you're talking to
/use <name>: talk to that session
@<name> <task>: send one task to a session without switching
@<folder> <task>: send one task to the session in that folder (like @~/repo/app), opening one there if there's none
/status [name]: what a session is doing, its queue and its last actions
/queue: every running and queued task, by number
/cancel #<n>: cancel task n (stops it if it's running)
/stop [name]: stop the running task and drop the queue
/new [name]: forget the conversation and start fresh
/close [name]: close a session (you go back to home)
/kill <name>: end a session now: stop its task and everything it started, drop its queue, refuse its approvals, close it
Each task gets a number. Answers start with ✅ DONE, ❌ FAILED, ❓ NEEDS INPUT, ⏹ STOPPED or ⏱ TIMED OUT and the number. A task sent to a busy session is queued (⏳ QUEUED, with its place in line) or refused (⛔ NOT RUN). Reply to a ❓ NEEDS INPUT in the same session. Risky actions wait for the Mac owner's approval.
Anything else goes to the current session. Live sessions are Claude Code windows open on the Mac.`, tildePath(b.Config.Dir))
}

func (b *Bridge) command(text string) {
	cmd, rest, _ := strings.Cut(text, " ")
	cmd, rest = strings.ToLower(cmd), strings.TrimSpace(rest)
	switch cmd {
	case "/help", "/?":
		b.say("", b.helpText())
	case "/sessions", "/list", "/ls":
		b.mu.Lock()
		t := b.listText()
		b.mu.Unlock()
		b.say("", t)
	case "/open":
		b.open(rest, false)
	case "/create", "/mkdir":
		b.open(rest, true)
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
	case "/status":
		if rest == "" {
			b.say("", b.overview())
			return
		}
		if s := b.find(rest); s != nil {
			b.say(s.Name, b.sessionStatus(s))
		}
	case "/queue", "/tasks":
		b.say("", b.queueText())
	case "/stop", "/cancel":
		if strings.HasPrefix(rest, "#") || (rest != "" && strings.Trim(rest, "0123456789") == "") {
			b.cancelTask(strings.TrimPrefix(rest, "#"))
			return
		}
		b.stopSession(rest)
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
		b.save()
		b.say(s.Name, "Started a new conversation.")
	case "/close", "/end":
		b.close(rest)
	case "/kill":
		if rest == "" {
			b.say("", "Which session? For example: claudecode:: /kill ems (/sessions lists them)")
			return
		}
		b.kill(rest)
	default:
		b.say("", fmt.Sprintf("Unknown command %s.\n%s", cmd, b.helpText()))
	}
}

// stopSession stops a session's running task and drops its queue.
func (b *Bridge) stopSession(name string) {
	s := b.find(name)
	if s == nil {
		return
	}
	if s.live != nil {
		s.live.notify(b.agent() + " asked to stop the current task. Stop what you're doing and reply with where you got to.")
		b.say(s.Name, "Asked the live session to stop.")
		return
	}
	s.mu.Lock()
	var dropped []string
	for _, j := range s.queue {
		dropped = append(dropped, fmt.Sprintf("#%d", j.ID))
	}
	s.queue = nil
	cancel, running := s.cancel, s.running
	s.mu.Unlock()
	if cancel != nil {
		cancel() // the worker reports ⏹ STOPPED
	}
	b.save()
	switch {
	case len(dropped) > 0:
		b.say(s.Name, "Dropped queued "+strings.Join(dropped, ", ")+".")
	case running == nil:
		b.say(s.Name, "Nothing was running in "+s.Name+".")
	}
}

// cancelTask cancels one task by number: dropped if queued, stopped if
// running.
func (b *Bridge) cancelTask(num string) {
	var id int
	if _, err := fmt.Sscan(num, &id); err != nil || id <= 0 {
		b.say("", "Which task? For example: claudecode:: /cancel #3 (/queue lists them)")
		return
	}
	b.mu.Lock()
	sessions := b.sortedSessions()
	b.mu.Unlock()
	for _, s := range sessions {
		s.mu.Lock()
		if s.running != nil && s.running.ID == id {
			cancel := s.cancel
			s.mu.Unlock()
			if cancel != nil {
				cancel() // the worker reports ⏹ STOPPED
			}
			return
		}
		for i, j := range s.queue {
			if j.ID == id {
				s.queue = append(s.queue[:i:i], s.queue[i+1:]...)
				s.mu.Unlock()
				b.save()
				b.say(s.Name, fmt.Sprintf("✖ Cancelled #%d %s; it hadn't started.", id, j.snippet()))
				return
			}
		}
		s.mu.Unlock()
	}
	b.say("", fmt.Sprintf("No task #%d is running or queued. /queue lists them.", id))
}

// overview is /status without a name: the current session, plus anything
// running elsewhere.
func (b *Bridge) overview() string {
	b.mu.Lock()
	cur := b.sessions[b.current]
	sessions := b.sortedSessions()
	paused, ownerPaused := b.paused, b.ownerPaused
	b.pruneRecent(time.Now())
	used := len(b.recent)
	b.mu.Unlock()
	var lines []string
	if ownerPaused {
		lines = append(lines, "⏸ Paused by the Mac's owner: nothing runs until they text “baton start”.")
	} else if paused {
		lines = append(lines, fmt.Sprintf("⏸ Over the limit of %d requests an hour.", b.Config.MaxPerHour))
	}
	if cur != nil {
		lines = append(lines, b.sessionStatus(cur))
	}
	for _, s := range sessions {
		if s == cur {
			continue
		}
		s.mu.Lock()
		busy := s.running != nil
		var r string
		if busy {
			r = fmt.Sprintf("%s: working on #%d %s for %s", s.Name, s.running.ID, s.running.snippet(), roundDur(time.Since(s.started)))
			if len(s.queue) > 0 {
				r += fmt.Sprintf(", %d queued", len(s.queue))
			}
		}
		s.mu.Unlock()
		if busy {
			lines = append(lines, r)
		}
	}
	if b.Config.MaxPerHour > 0 {
		lines = append(lines, fmt.Sprintf("Requests in the last hour: %d of %d.", used, b.Config.MaxPerHour))
	}
	return strings.Join(lines, "\n")
}

// sessionStatus describes one session: folder, what it's doing, its queue and
// its last actions.
func (b *Bridge) sessionStatus(s *session) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	lines := []string{fmt.Sprintf("%s · %s · %s", s.Name, s.kind(), tildePath(s.Dir))}
	switch {
	case s.live != nil:
		if s.liveSent != nil {
			lines = append(lines, fmt.Sprintf("Last task handed to it: #%d %s", s.liveSent.ID, s.liveSent.snippet()))
		}
		lines = append(lines, "It's a Claude Code window on the Mac; its progress shows there.")
		return strings.Join(lines, "\n")
	case s.running != nil:
		lines = append(lines, fmt.Sprintf("▶️ Working on #%d %s for %s", s.running.ID, s.running.snippet(), roundDur(time.Since(s.started))))
		if s.note != "" {
			lines = append(lines, "Progress: "+s.note)
		}
		if s.waiting != "" {
			lines = append(lines, "🔐 Waiting for the owner's "+s.waiting)
		}
	default:
		lines = append(lines, "💤 Idle")
	}
	if len(s.queue) > 0 {
		var q []string
		for _, j := range s.queue {
			q = append(q, fmt.Sprintf("#%d %s", j.ID, j.snippet()))
		}
		lines = append(lines, "Queued: "+strings.Join(q, ", "))
	}
	if last := s.recentSteps(3); len(last) > 0 {
		lines = append(lines, "Last actions: "+strings.Join(last, "; "))
	}
	return strings.Join(lines, "\n")
}

func (b *Bridge) queueText() string {
	b.mu.Lock()
	sessions := b.sortedSessions()
	b.mu.Unlock()
	var lines []string
	for _, s := range sessions {
		s.mu.Lock()
		if s.running != nil {
			lines = append(lines, fmt.Sprintf("#%d %s · running %s · %s", s.running.ID, s.Name, roundDur(time.Since(s.started)), s.running.snippet()))
		}
		for _, j := range s.queue {
			lines = append(lines, fmt.Sprintf("#%d %s · queued · %s", j.ID, s.Name, j.snippet()))
		}
		s.mu.Unlock()
	}
	if len(lines) == 0 {
		return "No tasks running or queued."
	}
	sort.SliceStable(lines, func(i, k int) bool { return lines[i] < lines[k] })
	return "Tasks:\n" + strings.Join(lines, "\n")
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
		if s.running != nil {
			state = fmt.Sprintf(", working on #%d", s.running.ID)
		}
		if len(s.queue) > 0 {
			state += fmt.Sprintf(", %d queued", len(s.queue))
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

// open starts a background session in a folder. /open needs the folder to
// exist (and suggests near matches when it doesn't); /create makes it. A
// folder outside the home session's folder needs the owner's approval.
func (b *Bridge) open(arg string, create bool) {
	folder, name := arg, ""
	if i := strings.LastIndex(strings.ToLower(arg), " as "); i >= 0 {
		folder, name = arg[:i], strings.TrimSpace(arg[i+4:])
	}
	dir := resolveDir(folder, b.Config.Dir)
	if dir == "" {
		b.say("", fmt.Sprintf("Which folder? For example: claudecode:: /open %s/my-project", tildePath(b.Config.Dir)))
		return
	}
	info, err := os.Stat(dir)
	switch {
	case err == nil && !info.IsDir():
		b.say("", fmt.Sprintf("%s is a file, not a folder.", tildePath(dir)))
		return
	case err != nil && !create:
		b.say("", b.missingFolder(dir))
		return
	}
	if b.Config.Approvals != approvalsOff && !within(dir, b.Config.Dir) {
		a := b.requestApproval("", 0, fmt.Sprintf("open a session in %s, outside %s", tildePath(dir), tildePath(b.Config.Dir)),
			"Claude Code would work in that folder with full access")
		go func() {
			if <-a.done; a.ok {
				b.openNow(dir, name, create)
			}
		}()
		return
	}
	b.openNow(dir, name, create)
}

func (b *Bridge) openNow(dir, name string, create bool) {
	created := false
	if _, err := os.Stat(dir); err != nil {
		if !create {
			b.say("", b.missingFolder(dir))
			return
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.say("", fmt.Sprintf("Couldn't create %s: %v", tildePath(dir), err))
			return
		}
		created = true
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
	b.logf("opened %s in %s", s.Name, dir)
	if created {
		b.say(s.Name, fmt.Sprintf("📁 Created a new, empty folder %s and opened session %s in it. Your next messages go to it; claudecode:: /close when you're done.", tildePath(dir), s.Name))
		return
	}
	b.say(s.Name, fmt.Sprintf("Opened session %s in %s. Your next messages go to it; claudecode:: /close when you're done.", s.Name, tildePath(dir)))
}

// missingFolder says a folder doesn't exist, with near matches.
func (b *Bridge) missingFolder(dir string) string {
	msg := tildePath(dir) + " doesn't exist."
	if near := nearFolders(dir); len(near) > 0 {
		for i, n := range near {
			near[i] = tildePath(n)
		}
		msg += " Did you mean " + strings.Join(near, " or ") + "? Open it with: claudecode:: /open " + near[0]
	}
	return msg + "\nTo make a new, empty folder there instead: claudecode:: /create " + tildePath(dir)
}

// nearFolders finds up to 3 folders next to dir with a similar name.
func nearFolders(dir string) []string {
	parent, want := filepath.Dir(dir), strings.ToLower(filepath.Base(dir))
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil
	}
	type cand struct {
		path string
		d    int
	}
	var cs []cand
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		got := strings.ToLower(e.Name())
		d := editDistance(want, got)
		if d <= max(2, len(want)/4) || (len(want) >= 3 && (strings.Contains(got, want) || strings.Contains(want, got) && len(got) >= 3)) {
			cs = append(cs, cand{filepath.Join(parent, e.Name()), d})
		}
	}
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].d < cs[j].d })
	var out []string
	for i := 0; i < len(cs) && i < 3; i++ {
		out = append(out, cs[i].path)
	}
	return out
}

func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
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
	b.forget(s.Name)
	s.stop()
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
	}
	var dropped []string
	if s.running != nil {
		dropped = append(dropped, fmt.Sprintf("#%d", s.running.ID))
	}
	for _, j := range s.queue {
		dropped = append(dropped, fmt.Sprintf("#%d", j.ID))
	}
	s.queue = nil
	sid := s.ClaudeID
	s.mu.Unlock()
	b.logf("closed %s", s.Name)
	msg := fmt.Sprintf("Closed %s. Now talking to home.", s.Name)
	if len(dropped) > 0 {
		msg += " Stopped and dropped " + strings.Join(dropped, ", ") + "."
	}
	if sid != "" {
		msg += fmt.Sprintf(" (To read it on the Mac: cd %s && claude --resume %s)", tildePath(s.Dir), sid)
	}
	b.say(homeSession, msg)
}

// kill ends a session by name (or by its folder) right away: its running
// task and everything that started are stopped, its queue is dropped, its
// pending approvals are refused, its grants are forgotten, and the session is
// closed. home stays, emptied, since it's the fallback.
func (b *Bridge) kill(name string) {
	b.mu.Lock()
	s := b.sessions[strings.ToLower(name)]
	if s == nil && (strings.Contains(name, "/") || strings.HasPrefix(name, "~")) {
		s = b.sessionIn(resolveDir(name, b.Config.Dir))
	}
	if s == nil {
		t := b.listText()
		b.mu.Unlock()
		b.say("", fmt.Sprintf("No session called %q. %s", name, t))
		return
	}
	if s.Name != homeSession && s.live == nil {
		delete(b.sessions, s.Name)
		if b.current == s.Name {
			b.current = homeSession
		}
	}
	b.mu.Unlock()
	refused := b.forget(s.Name)
	var parts []string
	if len(refused) > 0 {
		parts = append(parts, "refused approval "+strings.Join(refused, ", "))
	}
	if s.live != nil {
		s.live.close(b.agent() + " killed this session: stop what you were doing for it. Its messages no longer come here.")
		b.dropLive(s)
		b.logf("killed live session %s", s.Name)
		b.say(homeSession, fmt.Sprintf("☠️ Killed the live session %s (%s): disconnected, and told it to stop%s. Its window on the Mac stays open.", s.Name, tildePath(s.Dir), joinParts(parts)))
		return
	}
	if s.Name != homeSession {
		s.stop() // the worker ends without reporting
	}
	s.mu.Lock()
	if s.running != nil {
		parts = append([]string{fmt.Sprintf("stopped #%d and everything it started", s.running.ID)}, parts...)
	}
	var dropped []string
	for _, j := range s.queue {
		dropped = append(dropped, fmt.Sprintf("#%d", j.ID))
	}
	if len(dropped) > 0 {
		parts = append(parts, "dropped queued "+strings.Join(dropped, ", "))
	}
	s.queue = nil
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	b.save()
	b.logf("killed %s", s.Name)
	if s.Name == homeSession {
		b.say(homeSession, fmt.Sprintf("☠️ Killed home's work%s. home stays open: it's the fallback session.", joinParts(parts)))
		return
	}
	b.say(homeSession, fmt.Sprintf("☠️ Killed session %s (%s)%s. Now talking to home.", s.Name, tildePath(s.Dir), joinParts(parts)))
}

func joinParts(parts []string) string {
	if len(parts) == 0 {
		return ": nothing was running"
	}
	return ": " + strings.Join(parts, "; ")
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

// ---- live sessions and the approval gate -------------------------------------

// Frames on the local socket, one JSON object per line.
//
// live channel → baton: hello{dir}, reply{id, text, files}
// baton → live channel: welcome{name, agent}, request{task, text, files},
//
//	notice{text}, result{id, ok, error}, closed{text}
//
// gate → baton: approval{name, task, text, reason, always, grants}; baton → gate: decision{ok, text}
type hubFrame struct {
	Type   string   `json:"type"`
	ID     int64    `json:"id,omitempty"`
	Task   int      `json:"task,omitempty"`
	Name   string   `json:"name,omitempty"`
	Agent  string   `json:"agent,omitempty"`
	Dir    string   `json:"dir,omitempty"`
	Text   string   `json:"text,omitempty"`
	Reason string   `json:"reason,omitempty"`
	Files  []string `json:"files,omitempty"`
	OK     bool     `json:"ok,omitempty"`
	Error  string   `json:"error,omitempty"`
	Always bool     `json:"always,omitempty"` // approval: on the always-ask list
	Grants []string `json:"grants,omitempty"` // approval: what approving grants the session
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

func (l *liveConn) request(j *job) error {
	return l.write(hubFrame{Type: "request", Task: j.ID, Text: j.Text, Files: j.Files})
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
					b.logf("socket: accept failed: %v", err)
				}
				return
			}
			go b.serveConn(c)
		}
	}()
	return nil
}

// serveConn reads the first frame of a connection: a live session's hello or
// the gate's approval request.
func (b *Bridge) serveConn(c net.Conn) {
	defer c.Close()
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	if !sc.Scan() {
		return
	}
	var first hubFrame
	if json.Unmarshal(sc.Bytes(), &first) != nil {
		return
	}
	switch first.Type {
	case "approval":
		b.serveGate(c, first)
	case "hello":
		b.serveLive(c, sc, first)
	}
}

func (b *Bridge) serveLive(c net.Conn, sc *bufio.Scanner, hello hubFrame) {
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
	delete(b.grants, s.Name)
	if b.current == s.Name {
		b.current = homeSession
	}
	b.logf("live session %s left", s.Name)
}
