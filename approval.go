package main

// Approvals: with approvals on (the default), Baton runs Claude Code with a
// PreToolUse hook, `baton gate`, in front of every tool call. What needs
// approval is decided by what the call does (risk.go): reads and writes
// inside the session's folder go straight through; the first write to a
// folder outside it asks once, and approving grants that folder to the
// session until it closes; a short list always asks. A call that asks waits
// while Baton texts the conversation an approval code; it goes ahead only
// when the Mac's owner replies "approve <code>" from their own Apple ID. The
// agent can't approve: only messages the owner sends (is_from_me) count.
//
// The owner can also text "baton stop" to stop everything and pause Baton,
// "baton start" to resume, "baton kill <session>" to end one session, and
// "baton status".
//
// This guards against a tricked or confused agent and honest mistakes. It is
// not a sandbox: Claude Code still runs with the permission mode set up, and
// a process with full access could get around any check made on the same Mac.

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	approvalsRisky = "risky"
	approvalsOff   = "off"
)

// approvalWait is how long a risky action waits for the owner's answer.
var approvalWait = 20 * time.Minute

// describeAction says what a tool call would do, for the approval message.
func describeAction(tool string, input map[string]any) string {
	str := func(k string) string { v, _ := input[k].(string); return v }
	switch tool {
	case "Bash":
		return "run: " + shorten(str("command"), 300)
	case "Write":
		return "write " + tildePath(str("file_path"))
	case "Edit", "MultiEdit":
		return "edit " + tildePath(str("file_path"))
	case "NotebookEdit":
		return "edit " + tildePath(str("notebook_path"))
	case "Read", "Grep", "Glob", "LS", "NotebookRead":
		for _, k := range []string{"file_path", "path", "notebook_path"} {
			if p := str(k); p != "" {
				return "read " + tildePath(p)
			}
		}
	}
	b, _ := json.Marshal(input)
	return "use " + tool + " " + shorten(string(b), 200)
}

// ---- the hook: `baton gate` -------------------------------------------------

// cmdGate is Claude Code's PreToolUse hook. Exit 0 lets the tool call run;
// exit 2 blocks it, and what it printed to stderr is shown to Claude.
func cmdGate() int {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 16<<20))
	var in struct {
		ToolName  string         `json:"tool_name"`
		ToolInput map[string]any `json:"tool_input"`
		Cwd       string         `json:"cwd"`
	}
	if err != nil || json.Unmarshal(data, &in) != nil || in.ToolName == "" {
		fmt.Fprintln(os.Stderr, "Baton couldn't read this tool call, so it was blocked to be safe.")
		return 2
	}
	dir := os.Getenv("BATON_DIR")
	if dir == "" {
		dir = in.Cwd
	}
	v := classify(in.ToolName, in.ToolInput, dir, in.Cwd)
	if v.Why == "" {
		return 0
	}
	task, _ := strconv.Atoi(os.Getenv("BATON_TASK"))
	ok, msg := askApproval(os.Getenv("BATON_SOCK"), hubFrame{Type: "approval", Name: os.Getenv("BATON_SESSION"), Task: task,
		Text: describeAction(in.ToolName, in.ToolInput), Reason: v.Why, Always: v.Always, Grants: v.Grants})
	if ok {
		return 0
	}
	fmt.Fprintln(os.Stderr, msg)
	return 2
}

// askApproval asks Baton's background service for the owner's approval and
// waits for the answer.
func askApproval(sock string, f hubFrame) (bool, string) {
	blocked := "Blocked: this needs the Mac owner's approval (" + f.Reason + "), "
	if sock == "" {
		return false, blocked + "and Baton isn't there to ask. Don't try another way around it; finish what you can and say what was blocked."
	}
	c, err := net.Dial("unix", sock)
	if err != nil {
		return false, blocked + "and Baton couldn't be reached to ask. Don't try another way around it; finish what you can and say what was blocked."
	}
	defer c.Close()
	lc := &liveConn{conn: c}
	if err := lc.write(f); err != nil {
		return false, blocked + "and Baton couldn't be reached to ask."
	}
	c.SetReadDeadline(time.Now().Add(approvalWait + time.Minute))
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var d hubFrame
		if json.Unmarshal(sc.Bytes(), &d) == nil && d.Type == "decision" {
			if d.OK {
				return true, ""
			}
			return false, d.Text
		}
	}
	return false, blocked + "and no answer came."
}

// ---- Baton's side: asking the owner -----------------------------------------

type approval struct {
	code    string
	session string
	task    int
	action  string
	reason  string
	grants  []string      // what approving grants the session; nil for one-off approvals
	done    chan struct{} // closed once decided
	ok      bool          // the decision, set before done is closed
	timer   *time.Timer
}

func newCode(taken map[string]*approval) string {
	for {
		n, err := rand.Int(rand.Reader, big.NewInt(9000))
		if err != nil {
			n = big.NewInt(time.Now().UnixNano() % 9000)
		}
		code := strconv.Itoa(1000 + int(n.Int64()))
		if taken[code] == nil {
			return code
		}
	}
}

// requestApproval texts the conversation an approval request. The decision
// comes when the returned approval's done channel closes: ok only if the
// owner approved it in time.
func (b *Bridge) requestApproval(session string, task int, action, reason string) *approval {
	b.mu.Lock()
	a := b.newApproval(session, task, action, reason, nil)
	b.mu.Unlock()
	b.announce(a, false)
	return a
}

// newApproval registers a pending approval. Call with b.mu held, then announce it.
func (b *Bridge) newApproval(session string, task int, action, reason string, grants []string) *approval {
	if b.approvals == nil {
		b.approvals = map[string]*approval{}
	}
	a := &approval{code: newCode(b.approvals), session: session, task: task, action: action, reason: reason, grants: grants, done: make(chan struct{})}
	b.approvals[a.code] = a
	return a
}

// announce texts the conversation a pending approval. always: the action is
// on the always-ask list.
func (b *Bridge) announce(a *approval, always bool) {
	session, task, action, reason := a.session, a.task, a.action, a.reason
	b.mu.Lock()
	s := b.sessions[session]
	b.mu.Unlock()
	if s != nil {
		s.mu.Lock()
		s.waiting = fmt.Sprintf("approval %s, to %s", a.code, shorten(action, 80))
		s.mu.Unlock()
	}
	a.timer = time.AfterFunc(approvalWait, func() {
		if b.resolve(a.code, false) {
			b.say(session, fmt.Sprintf("⌛ Approval %s expired after %d minutes with no answer, so %s won't do that.", a.code, int(approvalWait.Minutes()), taskRef(task)))
		}
	})
	b.logf("approval %s requested (%s, task %d): %s", a.code, session, task, reason)
	what := "Claude Code wants to " + action
	if task > 0 {
		what = fmt.Sprintf("%s · Claude Code wants to %s", taskRef(task), action)
	}
	scope := ""
	switch {
	case len(a.grants) > 0:
		scope = "\nApproving also lets " + session + " " + grantText(a.grants) + " until the session is closed, without asking again."
	case always:
		scope = "\nThis kind of action always asks: approving allows it this once."
	}
	b.say(session, fmt.Sprintf("🔐 APPROVAL NEEDED · %s\nWhy: %s.%s\nTo allow it, the Mac's owner replies in this chat from their own phone or Mac: approve %s\nTo refuse: deny %s\nIt waits %d minutes, then refuses. %s can't approve this.",
		what, reason, scope, a.code, a.code, int(approvalWait.Minutes()), b.agent()))
}

// grantText says what grants allow: "write anywhere in ~/x and in ~/y".
func grantText(grants []string) string {
	var parts []string
	for _, g := range grants {
		if info, err := os.Stat(g); err == nil && !info.IsDir() {
			parts = append(parts, tildePath(g))
		} else {
			parts = append(parts, "anywhere in "+tildePath(g))
		}
	}
	return "write " + strings.Join(parts, " and ")
}

// granted reports whether the session may already write everywhere in paths.
// Call with b.mu held.
func (b *Bridge) granted(session string, paths []string) bool {
	return len(paths) > 0 && grantsCover(b.grants[session], paths)
}

// grantsCover reports whether grants cover every path.
func grantsCover(grants, paths []string) bool {
	for _, p := range paths {
		if !covered(p, grants) {
			return false
		}
	}
	return true
}

func covered(p string, grants []string) bool {
	for _, g := range grants {
		if within(p, g) {
			return true
		}
	}
	return false
}

// forget drops a session's grants and refuses its pending approvals; it
// returns their codes.
func (b *Bridge) forget(session string) []string {
	b.mu.Lock()
	delete(b.grants, session)
	var codes []string
	for c, a := range b.approvals {
		if a.session == session {
			codes = append(codes, c)
		}
	}
	b.mu.Unlock()
	sort.Strings(codes)
	for _, c := range codes {
		b.resolve(c, false)
	}
	return codes
}

func taskRef(task int) string {
	if task > 0 {
		return fmt.Sprintf("#%d", task)
	}
	return "it"
}

// resolve settles a pending approval; false if there was none with that code.
func (b *Bridge) resolve(code string, ok bool) bool {
	b.mu.Lock()
	a := b.approvals[code]
	delete(b.approvals, code)
	s := b.sessions[a.sessionName()]
	if a != nil && ok && len(a.grants) > 0 {
		if b.grants == nil {
			b.grants = map[string][]string{}
		}
		b.grants[a.session] = append(b.grants[a.session], a.grants...)
	}
	b.mu.Unlock()
	if a == nil {
		return false
	}
	if a.timer != nil {
		a.timer.Stop()
	}
	if s != nil {
		s.mu.Lock()
		s.waiting = ""
		s.mu.Unlock()
	}
	b.logf("approval %s: %v", code, ok)
	a.ok = ok
	close(a.done)
	return true
}

func (a *approval) sessionName() string {
	if a == nil {
		return ""
	}
	return a.session
}

// serveGate answers one `baton gate` connection. A write the session was
// already granted goes ahead at once; one an approval already waiting would
// grant waits for that approval; anything else asks the owner. If the hook
// goes away first (the task was stopped), the request is withdrawn.
func (b *Bridge) serveGate(c net.Conn, f hubFrame) {
	lc := &liveConn{conn: c}
	grantable := !f.Always && len(f.Grants) > 0
	b.mu.Lock()
	if grantable && b.granted(f.Name, f.Grants) {
		b.mu.Unlock()
		b.logf("allowed by an earlier approval (%s, task %d): %s", f.Name, f.Task, f.Reason)
		lc.write(hubFrame{Type: "decision", OK: true})
		return
	}
	var a *approval
	if grantable {
		for _, p := range b.approvals {
			if p.session == f.Name && len(p.grants) > 0 && grantsCover(p.grants, f.Grants) {
				a = p
				break
			}
		}
	}
	shared := a != nil
	if !shared {
		var grants []string
		if grantable {
			grants = f.Grants
		}
		a = b.newApproval(f.Name, f.Task, f.Text, f.Reason, grants)
	}
	b.mu.Unlock()
	if shared {
		b.logf("waiting for approval %s, which covers this too (%s, task %d)", a.code, f.Name, f.Task)
	} else {
		b.announce(a, f.Always)
	}
	gone := make(chan struct{})
	go func() {
		io.Copy(io.Discard, c)
		close(gone)
	}()
	select {
	case <-a.done:
		ok := a.ok
		d := hubFrame{Type: "decision", OK: ok}
		if ok {
			if !shared {
				msg := fmt.Sprintf("✔ Approved %s: Claude Code goes ahead with %s.", a.code, taskRef(f.Task))
				if len(a.grants) > 0 {
					msg += fmt.Sprintf(" %s may now %s until the session is closed.", f.Name, grantText(a.grants))
				}
				b.say(f.Name, msg)
			}
		} else {
			d.Text = "The Mac's owner didn't approve this (" + f.Reason + "). Don't try another way around it: finish what you can, say what was blocked, and end with STATUS: needs_input if you need a decision."
		}
		lc.write(d)
	case <-gone:
		if !shared && b.resolve(a.code, false) {
			b.say(f.Name, fmt.Sprintf("Approval %s isn't needed any more: %s stopped.", a.code, taskRef(f.Task)))
		}
	}
}

// ---- the owner's own messages ------------------------------------------------

var ownerApproval = regexp.MustCompile(`(?i)^\s*(approve|approved|allow|yes|ok|deny|denied|refuse|no|reject)\s+(\d{4})\s*[.!]?\s*$`)
var approveWords = map[string]bool{"approve": true, "approved": true, "allow": true, "yes": true, "ok": true}
var ownerCommand = regexp.MustCompile(`(?i)^\s*baton\s+(stop|pause|start|resume|status)\s*[.!]?\s*$`)
var ownerKill = regexp.MustCompile(`(?i)^\s*baton\s+kill\s+(\S+)\s*$`)

// isOwnerCommand reports whether the owner's message is meant for Baton.
// Baton's own messages start with "[Claude Code" and never match.
func isOwnerCommand(text string) bool {
	return ownerApproval.MatchString(text) || ownerCommand.MatchString(text) || ownerKill.MatchString(text)
}

// handleOwner acts on a message the owner typed in the conversation.
func (b *Bridge) handleOwner(text string, replay bool) {
	if m := ownerApproval.FindStringSubmatch(text); m != nil {
		if replay {
			return // approvals don't outlive a restart
		}
		ok := approveWords[strings.ToLower(m[1])]
		b.mu.Lock()
		a := b.approvals[m[2]]
		b.mu.Unlock()
		if a == nil {
			b.say("", fmt.Sprintf("No approval is waiting with code %s.", m[2]))
			return
		}
		b.resolve(m[2], ok)
		if !ok {
			b.say(a.session, fmt.Sprintf("✖ Refused %s: %s won't do that.", m[2], taskRef(a.task)))
		}
		return
	}
	if k := ownerKill.FindStringSubmatch(text); k != nil {
		if !replay {
			b.kill(strings.TrimRight(k[1], ".!"))
		}
		return
	}
	m := ownerCommand.FindStringSubmatch(text)
	if m == nil {
		return
	}
	switch strings.ToLower(m[1]) {
	case "stop", "pause":
		b.ownerStop()
	case "start", "resume":
		if replay {
			return
		}
		b.mu.Lock()
		was := b.ownerPaused
		b.ownerPaused = false
		b.saveState()
		b.mu.Unlock()
		if was {
			b.logf("resumed by the owner")
			b.say("", fmt.Sprintf("▶️ Baton is on again: %s can use Claude Code.", b.agent()))
		} else {
			b.say("", "Baton wasn't paused.")
		}
	case "status":
		if !replay {
			b.say("", b.overview())
		}
	}
}

// ownerStop stops every task, drops every queue, refuses pending approvals
// and pauses Baton until the owner texts "baton start".
func (b *Bridge) ownerStop() {
	b.mu.Lock()
	b.ownerPaused = true
	sessions := b.sortedSessions()
	var codes []string
	for c := range b.approvals {
		codes = append(codes, c)
	}
	b.grants = nil // nothing granted survives the stop switch
	b.saveState()
	b.mu.Unlock()
	for _, c := range codes {
		b.resolve(c, false)
	}
	var stopped, dropped []string
	for _, s := range sessions {
		if s.live != nil {
			s.live.notify("The Mac's owner stopped Baton. Stop what you're doing for " + b.agent() + " and don't reply to it until told otherwise.")
			continue
		}
		s.mu.Lock()
		for _, j := range s.queue {
			dropped = append(dropped, fmt.Sprintf("#%d", j.ID))
		}
		s.queue = nil
		if s.running != nil {
			stopped = append(stopped, fmt.Sprintf("#%d", s.running.ID))
		}
		cancel := s.cancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	b.mu.Lock()
	b.saveState()
	b.mu.Unlock()
	b.logf("stopped and paused by the owner")
	msg := "⏸ Stopped everything and paused Baton."
	if len(stopped) > 0 {
		msg += " Stopped " + strings.Join(stopped, ", ") + "."
	}
	if len(dropped) > 0 {
		msg += " Dropped queued " + strings.Join(dropped, ", ") + "."
	}
	msg += fmt.Sprintf(" %s's requests are ignored until the owner texts: baton start", b.agent())
	b.say("", msg)
}
