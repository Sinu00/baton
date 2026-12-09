package main

// Approvals: with approvals on (the default), Baton runs Claude Code with a
// PreToolUse hook, `baton gate`, in front of every tool call. Safe calls go
// straight through. A risky one (deleting outside the session's folder,
// force-pushing, touching secrets, writing outside the folder, publishing,
// connectors that change things…) waits while Baton texts the conversation
// an approval code; it goes ahead only when the Mac's owner replies
// "approve <code>" from their own Apple ID. The agent can't approve: only
// messages the owner sends (is_from_me) count.
//
// The owner can also text "baton stop" to stop everything and pause Baton,
// "baton start" to resume, and "baton status".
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
	"path/filepath"
	"regexp"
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

// ---- what counts as risky --------------------------------------------------

// assessRisk says why a tool call needs the owner's approval, or "" when it
// doesn't. dir is the session's folder.
func assessRisk(tool string, input map[string]any, dir string) string {
	str := func(k string) string { v, _ := input[k].(string); return v }
	switch tool {
	case "Bash":
		return bashRisk(str("command"), dir)
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		p := str("file_path")
		if p == "" {
			p = str("notebook_path")
		}
		if p == "" {
			return ""
		}
		full := expandPath(p, dir)
		if secretPath(full) {
			return "it changes private data (" + tildePath(full) + ")"
		}
		if outsideFolder(full, dir) {
			return "it changes " + tildePath(full) + ", outside the session's folder"
		}
	case "Read", "Grep", "Glob", "LS", "NotebookRead":
		for _, k := range []string{"file_path", "path", "notebook_path"} {
			if p := str(k); p != "" && secretPath(expandPath(p, dir)) {
				return "it reads private data (" + tildePath(expandPath(p, dir)) + ")"
			}
		}
	case "CronCreate", "RemoteTrigger", "ScheduleWakeup":
		return "it schedules work to run later, outside Baton"
	case "SendMessage":
		return "it sends instructions to another Claude session"
	default:
		if strings.HasPrefix(tool, "mcp__") {
			return mcpRisk(tool)
		}
	}
	return ""
}

var readOnlyVerb = regexp.MustCompile(`^(get|list|read|search|query|fetch|find|describe|lookup|look_up|view|show|count|check|whoami|guide|status|summar|explain|inspect|preview|validate|diff|resolve|tabs_context)`)

func mcpRisk(tool string) string {
	parts := strings.Split(tool, "__")
	if len(parts) < 3 {
		return ""
	}
	name := strings.ToLower(parts[len(parts)-1])
	if readOnlyVerb.MatchString(name) {
		return ""
	}
	return fmt.Sprintf("it uses the %s connector's %s tool, which can change things outside this Mac", parts[1], parts[len(parts)-1])
}

type rule struct {
	re  *regexp.Regexp
	why string
}

var bashRules = []rule{
	{regexp.MustCompile(`(^|[\s;&|(` + "`" + `])sudo\s`), "it runs a command as administrator (sudo)"},
	{regexp.MustCompile(`\bgit\b[^;&|\n]*\bpush\b[^;&|\n]*(\s--force\b|\s--force-with-lease\b|\s-[a-zA-Z]*f\b|\s\+\S)`), "it force-pushes with git, which can overwrite history on the remote"},
	{regexp.MustCompile(`\bgit\b[^;&|\n]*\breset\b[^;&|\n]*\s--hard\b`), "it throws away uncommitted changes (git reset --hard)"},
	{regexp.MustCompile(`\bgit\b[^;&|\n]*\bclean\b[^;&|\n]*\s-[a-zA-Z]*f`), "it deletes untracked files (git clean)"},
	{regexp.MustCompile(`\bgit\b[^;&|\n]*\bbranch\b[^;&|\n]*\s(-D|--delete\s+--force)\b`), "it deletes a git branch"},
	{regexp.MustCompile(`\bgit\b[^;&|\n]*\bstash\s+(drop|clear)\b`), "it deletes stashed changes"},
	{regexp.MustCompile(`\bgit\b[^;&|\n]*\b(checkout|restore)\b[^;&|\n]*\s(--\s+)?\.(\s|$)`), "it throws away uncommitted changes"},
	{regexp.MustCompile(`\bgh\s+[a-z-]+\s+delete\b|\bgh\s+api\b[^;&|\n]*-X\s*DELETE`), "it deletes something on GitHub"},
	{regexp.MustCompile(`\b(npm|pnpm|yarn|bun)\s+publish\b|\bcargo\s+publish\b|\btwine\s+upload\b|\bgem\s+push\b|\bpoetry\s+publish\b`), "it publishes a package"},
	{regexp.MustCompile(`\bosascript\b`), "it controls other apps through AppleScript (it could send messages)"},
	{regexp.MustCompile(`\bsecurity\s+(find-|dump-|export|delete-|add-|unlock|set-)`), "it uses the keychain"},
	{regexp.MustCompile(`\b(curl|wget)\b[^;&\n]*\|\s*(sudo\s+)?((ba|z|da|fi|k)?sh|python3?|node|ruby|perl)\b`), "it runs a script downloaded from the internet"},
	{regexp.MustCompile(`\bcurl\b[^;&|\n]*(\s-F\s|\s--form\b|\s(-d|--data[a-z-]*)\s*@|\s-T\s|\s--upload-file\b)`), "it uploads data with curl"},
	{regexp.MustCompile(`(^|[\s;&|(])(ssh|scp|sftp)\s|\brsync\b[^;&|\n]*\s\S+:\S*`), "it connects to another machine"},
	{regexp.MustCompile(`\b(shutdown|reboot|halt|pmset|nvram|csrutil|spctl|tccutil)\b`), "it changes system settings or restarts the Mac"},
	{regexp.MustCompile(`\bdiskutil\s+(erase|partition|reformat|zero|secureErase|apfs\s+delete)|\bmkfs\b|\bdd\b[^;&|\n]*\bof=`), "it erases or writes directly to a disk"},
	{regexp.MustCompile(`\blaunchctl\s+(load|unload|bootstrap|bootout|remove|enable|disable|submit)\b|\bcrontab\s+(-r|-e|[^-\s])`), "it changes background services or scheduled jobs"},
	{regexp.MustCompile(`\bdefaults\s+(write|delete)\b`), "it changes app settings (defaults write)"},
}

// secretRoots are folders and files under home with secrets or private data,
// Baton's own settings among them.
var secretRoots = []string{".ssh", ".aws", ".gnupg", ".netrc", ".config/gh", ".docker", ".kube", ".npmrc", ".pypirc",
	".password-store", ".baton", "Library/Keychains", "Library/Messages", "Library/Cookies", "Library/Mail"}

func secretPath(p string) bool {
	h := homeDir()
	for _, r := range secretRoots {
		if within(p, filepath.Join(h, r)) {
			return true
		}
	}
	return false
}

var secretMention = regexp.MustCompile(`(~|\$HOME|\$\{HOME\})/(\.ssh|\.aws|\.gnupg|\.netrc|\.config/gh|\.docker|\.kube|\.npmrc|\.pypirc|\.password-store|\.baton)\b|Library/(Keychains|Messages|Cookies|Mail)\b|\bchat\.db\b|\bid_(rsa|ed25519|ecdsa)\b`)

// bashRisk looks at a shell command: the rules above, secrets, and file
// commands and redirections aimed outside the session's folder.
func bashRisk(cmd, dir string) string {
	if strings.TrimSpace(cmd) == "" {
		return ""
	}
	if m := secretMention.FindString(cmd); m != "" {
		return "it touches private data (" + m + ")"
	}
	for _, r := range secretRoots {
		if p := filepath.Join(homeDir(), r); strings.Contains(cmd, p) {
			return "it touches private data (" + tildePath(p) + ")"
		}
	}
	for _, r := range bashRules {
		if r.re.MatchString(cmd) {
			return r.why
		}
	}
	for _, seg := range splitSegments(cmd) {
		if why := segmentRisk(shellWords(seg), dir); why != "" {
			return why
		}
		for _, m := range redirect.FindAllStringSubmatch(seg, -1) {
			if p := m[1]; isPathWord(p) && outsideFolder(expandPath(p, dir), dir) {
				return "it writes to " + p + ", outside the session's folder"
			}
		}
	}
	return ""
}

var redirect = regexp.MustCompile(`(?:^|[^0-9&<>])>>?\s*([^\s;&|<>()]+)`)

// splitSegments cuts a command line at ; && || | & and newlines, and pulls
// out $( … ) and backtick substitutions as segments of their own.
func splitSegments(cmd string) []string {
	var subs []string
	for _, re := range []*regexp.Regexp{regexp.MustCompile(`\$\(([^()]*)\)`), regexp.MustCompile("`([^`]*)`")} {
		for _, m := range re.FindAllStringSubmatch(cmd, -1) {
			subs = append(subs, m[1])
		}
	}
	parts := regexp.MustCompile(`&&|\|\||[;|&\n]`).Split(cmd, -1)
	return append(parts, subs...)
}

// shellWords splits a segment into words, honoring simple quotes.
func shellWords(s string) []string {
	var words []string
	var cur strings.Builder
	quote := rune(0)
	inWord := false
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

// regenerable folders: deleting them inside the session's folder is routine.
var regenerable = map[string]bool{"node_modules": true, "dist": true, "build": true, "out": true, ".next": true, ".nuxt": true,
	"target": true, "__pycache__": true, ".pytest_cache": true, ".cache": true, "coverage": true, "tmp": true, ".turbo": true,
	".venv": true, "venv": true, ".parcel-cache": true, "DerivedData": true, ".gradle": true}

func segmentRisk(words []string, dir string) string {
	// Skip leading VAR=value and wrappers that run the next word.
	for len(words) > 0 {
		w := words[0]
		if strings.Contains(w, "=") && !strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "/") {
			words = words[1:]
			continue
		}
		switch filepath.Base(w) {
		case "command", "builtin", "nohup", "time", "exec", "nice", "env", "xargs":
			words = words[1:]
			continue
		case "timeout", "gtimeout":
			if len(words) > 1 {
				words = words[2:]
				continue
			}
		}
		break
	}
	if len(words) == 0 {
		return ""
	}
	name, args := filepath.Base(words[0]), words[1:]
	var paths []string
	recursive := false
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			if a == "--recursive" || (!strings.HasPrefix(a, "--") && strings.ContainsAny(a, "rR")) {
				recursive = true
			}
			continue
		}
		paths = append(paths, a)
	}
	switch name {
	case "bash", "sh", "zsh", "dash", "fish":
		for i, a := range args {
			if a == "-c" && i+1 < len(args) {
				return bashRisk(args[i+1], dir)
			}
		}
	case "eval":
		return bashRisk(strings.Join(args, " "), dir)
	case "rm", "rmdir", "unlink", "shred", "srm", "trash":
		for _, t := range paths {
			p := expandPath(t, dir)
			if isTemp(p) {
				continue
			}
			if outsideFolder(p, dir) {
				return "it deletes " + t + ", outside the session's folder"
			}
			if p == filepath.Clean(dir) {
				return "it deletes the whole session folder"
			}
			if base := filepath.Base(p); recursive && !regenerable[base] {
				if strings.ContainsAny(t, "*?") || base == ".git" {
					return "it deletes " + t + " and everything in it"
				}
				return "it deletes the folder " + t + " and everything in it"
			}
		}
	case "find":
		for _, a := range args {
			if a == "-delete" || a == "rm" {
				return "it deletes the files find matches"
			}
		}
	case "mv":
		for _, t := range paths {
			if isPathWord(t) && outsideFolder(expandPath(t, dir), dir) {
				return "it moves files to or from " + t + ", outside the session's folder"
			}
		}
	case "cp", "rsync", "ln", "install", "ditto":
		if len(paths) > 1 {
			if t := paths[len(paths)-1]; isPathWord(t) && outsideFolder(expandPath(t, dir), dir) {
				return "it copies files into " + t + ", outside the session's folder"
			}
		}
	case "tee", "touch", "mkdir", "chmod", "chown", "truncate":
		for _, t := range paths {
			if isPathWord(t) && outsideFolder(expandPath(t, dir), dir) {
				return "it changes " + t + ", outside the session's folder"
			}
		}
	}
	return ""
}

// isPathWord reports whether a word looks like a file path rather than a
// flag, mode or variable Baton can't resolve.
func isPathWord(w string) bool {
	if w == "" || strings.HasPrefix(w, "-") {
		return false
	}
	if strings.HasPrefix(w, "$") && !strings.HasPrefix(w, "$HOME") && !strings.HasPrefix(w, "${HOME}") && !strings.HasPrefix(w, "$TMPDIR") {
		return false
	}
	return true
}

// expandPath resolves a path Claude wrote, relative to dir.
func expandPath(p, dir string) string {
	p = strings.Trim(p, `'"`)
	switch {
	case strings.HasPrefix(p, "$HOME"):
		p = homeDir() + p[len("$HOME"):]
	case strings.HasPrefix(p, "${HOME}"):
		p = homeDir() + p[len("${HOME}"):]
	case strings.HasPrefix(p, "$TMPDIR"):
		p = filepath.Join(os.TempDir(), p[len("$TMPDIR"):])
	case strings.HasPrefix(p, "~"):
		p = expandHome(p)
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return filepath.Clean(p)
}

func within(p, root string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(p))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func isTemp(p string) bool {
	if p == "/dev/null" || strings.HasPrefix(p, "/dev/fd/") || p == "/dev/stdout" || p == "/dev/stderr" {
		return true
	}
	for _, t := range []string{"/tmp", "/private/tmp", "/var/folders", "/private/var/folders", os.TempDir()} {
		if within(p, t) {
			return true
		}
	}
	return false
}

func outsideFolder(p, dir string) bool { return !within(p, dir) && !isTemp(p) }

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
	why := assessRisk(in.ToolName, in.ToolInput, dir)
	if why == "" {
		return 0
	}
	task, _ := strconv.Atoi(os.Getenv("BATON_TASK"))
	ok, msg := askApproval(os.Getenv("BATON_SOCK"), hubFrame{Type: "approval", Name: os.Getenv("BATON_SESSION"), Task: task,
		Text: describeAction(in.ToolName, in.ToolInput), Reason: why})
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
	done    chan bool // gets the decision once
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
// arrives on the returned approval's done channel: true only if the owner
// approved it in time.
func (b *Bridge) requestApproval(session string, task int, action, reason string) *approval {
	b.mu.Lock()
	if b.approvals == nil {
		b.approvals = map[string]*approval{}
	}
	a := &approval{code: newCode(b.approvals), session: session, task: task, action: action, reason: reason, done: make(chan bool, 1)}
	b.approvals[a.code] = a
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
	b.say(session, fmt.Sprintf("🔐 APPROVAL NEEDED · %s\nWhy: %s.\nTo allow it, the Mac's owner replies in this chat from their own phone or Mac: approve %s\nTo refuse: deny %s\nIt waits %d minutes, then refuses. %s can't approve this.",
		what, reason, a.code, a.code, int(approvalWait.Minutes()), b.agent()))
	return a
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
	a.done <- ok
	return true
}

func (a *approval) sessionName() string {
	if a == nil {
		return ""
	}
	return a.session
}

// serveGate answers one `baton gate` connection: ask the owner, then tell the
// hook. If the hook goes away first (the task was stopped), the request is
// withdrawn.
func (b *Bridge) serveGate(c net.Conn, f hubFrame) {
	a := b.requestApproval(f.Name, f.Task, f.Text, f.Reason)
	gone := make(chan struct{})
	go func() {
		io.Copy(io.Discard, c)
		close(gone)
	}()
	lc := &liveConn{conn: c}
	select {
	case ok := <-a.done:
		d := hubFrame{Type: "decision", OK: ok}
		if ok {
			b.say(f.Name, fmt.Sprintf("✔ Approved %s: Claude Code goes ahead with %s.", a.code, taskRef(f.Task)))
		} else {
			d.Text = "The Mac's owner didn't approve this (" + f.Reason + "). Don't try another way around it: finish what you can, say what was blocked, and end with STATUS: needs_input if you need a decision."
		}
		lc.write(d)
	case <-gone:
		if b.resolve(a.code, false) {
			b.say(f.Name, fmt.Sprintf("Approval %s isn't needed any more: %s stopped.", a.code, taskRef(f.Task)))
		}
	}
}

// ---- the owner's own messages ------------------------------------------------

var ownerApproval = regexp.MustCompile(`(?i)^\s*(approve|approved|allow|yes|ok|deny|denied|refuse|no|reject)\s+(\d{4})\s*[.!]?\s*$`)
var approveWords = map[string]bool{"approve": true, "approved": true, "allow": true, "yes": true, "ok": true}
var ownerCommand = regexp.MustCompile(`(?i)^\s*baton\s+(stop|pause|start|resume|status)\s*[.!]?\s*$`)

// isOwnerCommand reports whether the owner's message is meant for Baton.
// Baton's own messages start with "[Claude Code" and never match.
func isOwnerCommand(text string) bool {
	return ownerApproval.MatchString(text) || ownerCommand.MatchString(text)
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
