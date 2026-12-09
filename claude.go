package main

// Running Claude Code for a background task: `claude -p` with stream-json
// output, so Baton sees each step as it happens (for progress updates and
// /status), in its own process group, so /stop and timeouts end everything it
// started (builds, ffmpeg, dev servers), not only Claude Code itself.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// runSpec is one task for a background session.
type runSpec struct {
	Dir       string
	Prompt    string
	SessionID string // the Claude Code conversation to resume; empty starts one
	Session   string // the Baton session's name, for the approval gate
	Task      int
	Progress  func(progressEvent) // called as Claude works; may be nil
}

// progressEvent is something Claude did or said about its progress.
type progressEvent struct {
	Step string // a tool call, described: "ran the tests", "edited app.ts"
	Note string // a PROGRESS: line Claude wrote, or its todo list's state
}

type runResult struct {
	Reply     string
	SessionID string
	Fresh     bool // the saved conversation couldn't be resumed, so this ran in a new one
}

type claudeResult struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	IsError   bool   `json:"is_error"`
	Result    string `json:"result"`
	SessionID string `json:"session_id"`
	NumTurns  int    `json:"num_turns"`
}

func (b *Bridge) runClaude(ctx context.Context, spec runSpec) (runResult, error) {
	res, got, err := b.claudeOnce(ctx, spec)
	// A conversation that can't be resumed fails before the first turn: no
	// result at all, or an error result after zero turns.
	if err != nil && spec.SessionID != "" && ctx.Err() == nil && (!got || res.NumTurns == 0) {
		// The saved conversation may be gone: start a new one, and say so.
		b.logf("resume failed (%v): starting a new conversation", err)
		spec.SessionID = ""
		res, _, err = b.claudeOnce(ctx, spec)
		return runResult{Reply: res.Result, SessionID: res.SessionID, Fresh: true}, err
	}
	return runResult{Reply: res.Result, SessionID: res.SessionID}, err
}

// claudeOnce runs Claude Code once. got reports whether it produced a result
// event at all (false: it failed before starting, as when a resume fails).
func (b *Bridge) claudeOnce(ctx context.Context, spec runSpec) (res claudeResult, got bool, err error) {
	args := []string{"-p", "--output-format", "stream-json", "--verbose",
		"--permission-mode", b.Config.PermissionMode,
		"--append-system-prompt", systemPrompt(b.agent())}
	if s := b.gateSettings(); s != "" {
		args = append(args, "--settings", s)
	}
	if spec.SessionID != "" {
		args = append(args, "--resume", spec.SessionID)
	}
	cmd := exec.CommandContext(ctx, b.Config.Claude, args...)
	cmd.Dir = spec.Dir
	cmd.Stdin = strings.NewReader(spec.Prompt) // never on the command line, where it could read as a flag
	cmd.Env = append(claudeEnv(),
		"BATON_SESSION="+spec.Session,
		"BATON_TASK="+strconv.Itoa(spec.Task),
		"BATON_DIR="+spec.Dir,
		"BATON_SOCK="+b.SocketPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		killTree(cmd.Process.Pid)
		return nil
	}
	cmd.WaitDelay = 10 * time.Second
	var stderr limitedBuffer
	cmd.Stderr = &stderr
	p := &streamParser{progress: spec.Progress}
	out := &lineWriter{fn: p.line}
	cmd.Stdout = out
	runErr := cmd.Run()
	out.flush()
	if ctx.Err() != nil {
		return p.result, p.got, ctx.Err()
	}
	if !p.got {
		msg := strings.TrimSpace(p.junk.String() + " " + stderr.String())
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		return claudeResult{}, false, errors.New("Claude Code didn't answer: " + msg)
	}
	res = p.result
	if res.IsError {
		if res.Result == "" {
			res.Result = res.Subtype
		}
		return res, true, errors.New(res.Result)
	}
	return res, true, nil
}

// gateSettings is the --settings JSON that puts `baton gate` in front of
// every tool call (a PreToolUse hook), or "" when approvals are off.
func (b *Bridge) gateSettings() string {
	if b.Config.Approvals == approvalsOff || b.GateCommand == "" || b.SocketPath == "" {
		return ""
	}
	hook := map[string]any{
		"type":    "command",
		"command": shellQuote(b.GateCommand) + " gate",
		"timeout": int((approvalWait + time.Minute).Seconds()),
	}
	s, _ := json.Marshal(map[string]any{"hooks": map[string]any{
		"PreToolUse": []any{map[string]any{"matcher": "*", "hooks": []any{hook}}},
	}})
	return string(s)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// killTree ends a process, its process group and every descendant (some
// tools start their own groups): SIGTERM first, SIGKILL 3 seconds later.
// Descendants are found before anything is killed, since orphans lose their
// parent link.
func killTree(pid int) {
	pids := descendants(pid)
	syscall.Kill(-pid, syscall.SIGTERM)
	syscall.Kill(pid, syscall.SIGTERM)
	for _, p := range pids {
		syscall.Kill(p, syscall.SIGTERM)
	}
	time.AfterFunc(3*time.Second, func() {
		syscall.Kill(-pid, syscall.SIGKILL)
		syscall.Kill(pid, syscall.SIGKILL)
		for _, p := range pids {
			syscall.Kill(p, syscall.SIGKILL)
		}
	})
}

// descendants lists every process below root, from `ps`.
func descendants(root int) []int {
	out, err := exec.Command("/bin/ps", "-A", "-o", "pid=,ppid=").Output()
	if err != nil {
		return nil
	}
	children := map[int][]int{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil {
			children[ppid] = append(children[ppid], pid)
		}
	}
	var all []int
	queue := []int{root}
	seen := map[int]bool{root: true}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, c := range children[p] {
			if !seen[c] {
				seen[c] = true
				all = append(all, c)
				queue = append(queue, c)
			}
		}
	}
	return all
}

// ---- stream-json ------------------------------------------------------------

// lineWriter hands each complete line written to it to fn.
type lineWriter struct {
	buf []byte
	fn  func([]byte)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.fn(w.buf[:i])
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}

func (w *lineWriter) flush() {
	if len(bytes.TrimSpace(w.buf)) > 0 {
		w.fn(w.buf)
	}
	w.buf = nil
}

// limitedBuffer keeps the first 4 KB written to it.
type limitedBuffer struct{ b bytes.Buffer }

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := 4096 - l.b.Len(); room > 0 {
		if len(p) > room {
			l.b.Write(p[:room])
		} else {
			l.b.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return l.b.String() }

// streamParser reads Claude Code's stream-json events.
type streamParser struct {
	progress func(progressEvent)
	result   claudeResult
	got      bool
	junk     limitedBuffer // lines that aren't JSON: error messages
}

var progressLine = regexp.MustCompile(`(?m)^[ \t]*PROGRESS:[ \t]*(.+?)[ \t]*$`)

func (p *streamParser) line(l []byte) {
	l = bytes.TrimSpace(l)
	if len(l) == 0 {
		return
	}
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(l, &ev) != nil {
		p.junk.Write(append(l, ' '))
		return
	}
	switch ev.Type {
	case "result":
		var r claudeResult
		if json.Unmarshal(l, &r) == nil {
			p.result, p.got = r, true
		}
	case "assistant":
		var blocks []struct {
			Type  string          `json:"type"`
			Name  string          `json:"name"`
			Text  string          `json:"text"`
			Input json.RawMessage `json:"input"`
		}
		if json.Unmarshal(ev.Message.Content, &blocks) != nil || p.progress == nil {
			return
		}
		for _, c := range blocks {
			switch c.Type {
			case "tool_use":
				if c.Name == "TodoWrite" {
					if n := todoNote(c.Input); n != "" {
						p.progress(progressEvent{Note: n})
					}
					continue
				}
				if s := describeTool(c.Name, c.Input); s != "" {
					p.progress(progressEvent{Step: s})
				}
			case "text":
				for _, m := range progressLine.FindAllStringSubmatch(c.Text, -1) {
					p.progress(progressEvent{Note: shorten(m[1], 160)})
				}
			}
		}
	}
}

// todoNote turns a TodoWrite list into "step 2 of 4: Running the build".
func todoNote(input json.RawMessage) string {
	var in struct {
		Todos []struct {
			Content    string `json:"content"`
			Status     string `json:"status"`
			ActiveForm string `json:"activeForm"`
		} `json:"todos"`
	}
	if json.Unmarshal(input, &in) != nil || len(in.Todos) == 0 {
		return ""
	}
	done, current := 0, ""
	for _, t := range in.Todos {
		switch t.Status {
		case "completed":
			done++
		case "in_progress":
			if current == "" {
				current = t.ActiveForm
				if current == "" {
					current = t.Content
				}
			}
		}
	}
	if current == "" {
		return fmt.Sprintf("%d of %d steps done", done, len(in.Todos))
	}
	return fmt.Sprintf("step %d of %d: %s", min(done+1, len(in.Todos)), len(in.Todos), shorten(current, 100))
}

// describeTool says in a few words what a tool call does; "" for calls not
// worth reporting.
func describeTool(name string, input json.RawMessage) string {
	var in map[string]any
	json.Unmarshal(input, &in)
	str := func(k string) string { v, _ := in[k].(string); return v }
	base := func(k string) string { return filepath.Base(str(k)) }
	switch name {
	case "Bash":
		if d := str("description"); d != "" {
			return shorten(lowerFirst(d), 80)
		}
		return "ran " + shorten(strings.Join(strings.Fields(str("command")), " "), 70)
	case "Edit", "MultiEdit":
		return "edited " + base("file_path")
	case "Write":
		return "wrote " + base("file_path")
	case "NotebookEdit":
		return "edited " + base("notebook_path")
	case "Read":
		return "read " + base("file_path")
	case "Grep", "Glob", "LS":
		return "searched the files"
	case "WebSearch":
		return "searched the web for " + shorten(str("query"), 60)
	case "WebFetch":
		if u, err := url.Parse(str("url")); err == nil && u.Host != "" {
			return "read " + u.Host
		}
		return "read a web page"
	case "Task", "Agent":
		if d := str("description"); d != "" {
			return "started a helper: " + shorten(lowerFirst(d), 60)
		}
		return "started a helper"
	case "ToolSearch", "TodoRead", "TaskStop", "TaskOutput", "BashOutput", "KillShell", "Monitor":
		return ""
	}
	if strings.HasPrefix(name, "mcp__") {
		parts := strings.Split(name, "__")
		if len(parts) >= 3 {
			return fmt.Sprintf("used %s (%s)", parts[len(parts)-1], parts[1])
		}
	}
	return "used " + name
}

func lowerFirst(s string) string {
	r := []rune(s)
	if len(r) > 1 && r[0] >= 'A' && r[0] <= 'Z' && !(r[1] >= 'A' && r[1] <= 'Z') {
		r[0] += 'a' - 'A'
	}
	return string(r)
}

func shorten(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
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
