package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRealClaudeGate runs the real Claude Code with Baton's approval hook:
// a risky command waits for the owner, is blocked when denied and runs when
// approved. It spends a little Claude usage, so it only runs when asked:
//
//	BATON_REAL_CLAUDE=1 go test -run TestRealClaudeGate -v
func TestRealClaudeGate(t *testing.T) {
	if os.Getenv("BATON_REAL_CLAUDE") == "" {
		t.Skip("set BATON_REAL_CLAUDE=1 to run against the real Claude Code")
	}
	claude := findClaude()
	if _, err := exec.LookPath(claude); err != nil {
		t.Skip("no claude binary")
	}
	bin := filepath.Join(t.TempDir(), "baton")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	work := t.TempDir()
	sender := &fakeSender{}
	b := &Bridge{
		Config:        Config{Handles: []string{agentHandle}, AgentName: "Instinct", Dir: work, Claude: claude, PermissionMode: "bypassPermissions", TimeoutMin: 5, MaxPerHour: 100, Approvals: approvalsRisky},
		Sender:        sender,
		StatePath:     filepath.Join(t.TempDir(), "sessions.json"),
		SocketPath:    shortSocket(t),
		GateCommand:   bin,
		WorkingAfter:  time.Hour,
		ProgressEvery: time.Hour,
	}
	b.defaults()
	startNoWatch(t, b)

	// The owner answers each approval request as it arrives.
	answer := func(word string) (stop func()) {
		done := make(chan struct{})
		go func() {
			seen := 0
			for {
				select {
				case <-done:
					return
				case <-time.After(100 * time.Millisecond):
				}
				sender.mu.Lock()
				msgs := append([]string(nil), sender.texts...)
				sender.mu.Unlock()
				for _, m := range msgs[seen:] {
					if c := codeRe.FindStringSubmatch(m); c != nil && strings.Contains(m, "APPROVAL NEEDED") {
						b.handleOwner(word+" "+c[1], false)
					}
				}
				seen = len(msgs)
			}
		}()
		return func() { close(done) }
	}

	run := func(word string) (string, []string) {
		sender.mu.Lock()
		sender.texts = nil
		sender.mu.Unlock()
		stop := answer(word)
		defer stop()
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		res, err := b.runClaude(ctx, runSpec{Dir: work, Prompt: "Run exactly this shell command once: osascript -e 'return 1'\nThen tell me in one line what it printed, or that it was blocked. Don't try anything else.", Session: "home", Task: 1})
		if err != nil {
			t.Fatalf("%s: %v", word, err)
		}
		sender.mu.Lock()
		defer sender.mu.Unlock()
		return res.Reply, append([]string(nil), sender.texts...)
	}

	reply, msgs := run("deny")
	t.Logf("denied → %q", reply)
	if !strings.Contains(strings.Join(msgs, "\n"), "APPROVAL NEEDED") {
		t.Fatalf("no approval asked: %q", msgs)
	}
	if !strings.Contains(strings.ToLower(reply), "block") && !strings.Contains(strings.ToLower(reply), "approv") && !strings.Contains(strings.ToLower(reply), "denied") {
		t.Errorf("denied run doesn't say it was blocked: %q", reply)
	}

	reply, msgs = run("approve")
	t.Logf("approved → %q", reply)
	if !strings.Contains(strings.Join(msgs, "\n"), "✔ Approved") || !strings.Contains(reply, "1") {
		t.Errorf("approved run: %q / %q", reply, msgs)
	}
}
