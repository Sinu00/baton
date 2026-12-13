package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- grants: one approval per folder, per session --------------------------------

func TestGrantSticksForSessionAndFolder(t *testing.T) {
	b, sender, home := newTestBridge(t, &fakeClaude{})
	b.SocketPath = shortSocket(t)
	startNoWatch(t, b)
	other := filepath.Join(home, "repo", "virallensproject")

	type answer struct {
		ok  bool
		msg string
	}
	ask := func(session string, f hubFrame) chan answer {
		ch := make(chan answer, 1)
		f.Type, f.Name, f.Task = "approval", session, 53
		go func() {
			ok, msg := askApproval(b.SocketPath, f)
			ch <- answer{ok, msg}
		}()
		return ch
	}
	write := func(file string) hubFrame {
		return hubFrame{Text: "write " + file, Reason: "it writes to " + file + ", outside the session's folder", Grants: []string{other}}
	}

	// Two writes at once into the same folder: one approval covers both.
	r1 := ask("home", write(filepath.Join(other, "CLAUDE.md")))
	req := last(waitSent(t, sender, 1))
	code := approvalCode(t, req)
	if !strings.Contains(req, "Approving also lets home write anywhere in ~/repo/virallensproject until the session is closed") {
		t.Fatalf("request doesn't say what it grants: %q", req)
	}
	r2 := ask("home", write(filepath.Join(other, "API.md")))
	time.Sleep(100 * time.Millisecond)
	b.handleOwner("approve "+code, false)
	if a, b := <-r1, <-r2; !a.ok || !b.ok {
		t.Fatalf("approved but blocked: %+v %+v", a, b)
	}
	if got := last(waitSent(t, sender, 2)); !strings.Contains(got, "✔ Approved "+code) || !strings.Contains(got, "home may now write anywhere in ~/repo/virallensproject") {
		t.Fatalf("confirmation %q", got)
	}

	// The next writes there go straight through, with no message.
	for _, f := range []string{"web/package.json", "web/lib/types.ts", "web/lib/api.ts"} {
		if a := <-ask("home", write(filepath.Join(other, f))); !a.ok {
			t.Fatalf("%s blocked after the grant: %q", f, a.msg)
		}
	}
	// Another folder, or another session, asks again.
	r := ask("home", hubFrame{Text: "write ~/Desktop/x", Reason: "outside", Grants: []string{filepath.Join(home, "Desktop")}})
	code = approvalCode(t, last(waitSent(t, sender, 3)))
	b.handleOwner("deny "+code, false)
	if a := <-r; a.ok {
		t.Fatal("denied but allowed")
	}
	b.mu.Lock()
	b.addBackground(&session{Name: "ems", Dir: filepath.Join(home, "repo", "ems")})
	b.mu.Unlock()
	r = ask("ems", write(filepath.Join(other, "x.md")))
	code = approvalCode(t, last(waitSent(t, sender, 5)))
	b.handleOwner("deny "+code, false)
	<-r

	// The always-ask list is never covered by a grant.
	always := hubFrame{Text: "run: rm -rf ~/repo/virallensproject/web", Reason: "it deletes it", Always: true}
	r = ask("home", always)
	code = approvalCode(t, last(waitSent(t, sender, 7)))
	if req := last(waitSent(t, sender, 7)); !strings.Contains(req, "always asks: approving allows it this once") {
		t.Fatalf("always-ask request %q", req)
	}
	b.handleOwner("approve "+code, false)
	<-r
	r = ask("home", always)
	code = approvalCode(t, last(waitSent(t, sender, 9)))
	b.handleOwner("deny "+code, false)
	<-r

	// Killing the session forgets its grants.
	b.kill("home")
	waitSent(t, sender, 11)
	r = ask("home", write(filepath.Join(other, "again.md")))
	approvalCode(t, last(waitSent(t, sender, 12)))
}

// ---- the pool: a session per folder ----------------------------------------------

func TestMessageForFolderOpensSession(t *testing.T) {
	claude := &fakeClaude{}
	b, sender, home := newTestBridge(t, claude)
	app := filepath.Join(home, "repo", "app")
	os.MkdirAll(app, 0o755)
	startNoWatch(t, b)

	b.Handle(agentHandle, "@~/repo/app build it", nil)
	msgs := waitSent(t, sender, 2)
	if !strings.Contains(msgs[0], "📂 No session was open in ~/repo/app, so Baton opened app there for #1 “build it”") {
		t.Fatalf("open %q", msgs[0])
	}
	if got := last(msgs); got != "[Claude Code · app] ✅ DONE · #1 “build it”\nanswer to build it" {
		t.Fatalf("answer %q", got)
	}
	// The same folder, written another way, reaches the same session.
	b.Handle(agentHandle, "@repo/app/ and test it", nil)
	if got := last(waitSent(t, sender, 3)); got != "[Claude Code · app] ✅ DONE · #2 “and test it”\nanswer to and test it" {
		t.Fatalf("second %q", got)
	}
	calls := claude.callList()
	if len(calls) != 2 || calls[0].dir != app || calls[1].dir != app || calls[1].sid != "sid-app" {
		t.Fatalf("calls %+v", calls)
	}
	// Sending to a folder doesn't switch the current session.
	b.mu.Lock()
	cur := b.current
	b.mu.Unlock()
	if cur != homeSession {
		t.Errorf("current is %q", cur)
	}
	// The home session's own folder goes to home.
	b.Handle(agentHandle, "@~/ hello", nil)
	if got := last(waitSent(t, sender, 4)); !strings.HasPrefix(got, "[Claude Code · home] ✅ DONE · #3") {
		t.Fatalf("home folder %q", got)
	}
	// A folder that doesn't exist is refused, out loud.
	b.Handle(agentHandle, "@~/repo/nope do it", nil)
	if got := last(waitSent(t, sender, 5)); !strings.Contains(got, "⛔ NOT RUN · “do it”: ~/repo/nope doesn't exist") {
		t.Fatalf("missing %q", got)
	}
}

func TestMessageForFolderOutsideHomeNeedsApproval(t *testing.T) {
	b, sender, home := newTestBridge(t, &fakeClaude{})
	b.Config.Dir = filepath.Join(home, "repo")
	os.MkdirAll(b.Config.Dir, 0o755)
	os.MkdirAll(filepath.Join(home, "Documents"), 0o755)
	startNoWatch(t, b)
	b.Handle(agentHandle, `@"~/Documents" sort these`, nil)
	req := last(waitSent(t, sender, 1))
	if !strings.Contains(req, "open a session in ~/Documents, outside ~/repo, and run “sort these” there") {
		t.Fatalf("approval %q", req)
	}
	b.handleOwner("approve "+approvalCode(t, req), false)
	if got := last(waitSent(t, sender, 3)); got != "[Claude Code · documents] ✅ DONE · #1 “sort these”\nanswer to sort these" {
		t.Fatalf("after approval %q", got)
	}
}

// ---- busy sessions and refusals ----------------------------------------------------

func TestQueueFullIsRefusedOutLoud(t *testing.T) {
	claude := &fakeClaude{block: make(chan struct{})}
	defer close(claude.block)
	b, sender, _ := newTestBridge(t, claude)
	startNoWatch(t, b)
	b.Handle(agentHandle, "first", nil)
	for len(claude.callList()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	for i := 0; i < maxQueue; i++ {
		b.Handle(agentHandle, "more", nil)
	}
	got := waitSent(t, sender, maxQueue)
	if !strings.Contains(got[maxQueue-1], fmt.Sprintf("number %d in line in home", maxQueue)) {
		t.Fatalf("last ack %q", got[maxQueue-1])
	}
	b.Handle(agentHandle, "one too many", nil)
	if got := last(waitSent(t, sender, maxQueue+1)); !strings.Contains(got, "⛔ NOT RUN · #34 “one too many”") {
		t.Fatalf("refusal %q", got)
	}
}

// ---- kill ---------------------------------------------------------------------------

func TestKillSessionByName(t *testing.T) {
	claude := &fakeClaude{block: make(chan struct{})}
	b, sender, _ := newTestBridge(t, claude)
	b.SocketPath = shortSocket(t)
	startNoWatch(t, b)
	b.Handle(agentHandle, "/create repo/p", nil)
	waitSent(t, sender, 1)
	b.Handle(agentHandle, "long task", nil)
	for len(claude.callList()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	b.Handle(agentHandle, "queued task", nil)
	waitSent(t, sender, 2)
	res := make(chan bool, 1)
	go func() {
		ok, _ := askApproval(b.SocketPath, hubFrame{Type: "approval", Name: "p", Task: 1, Text: "run: x", Reason: "x", Always: true})
		res <- ok
	}()
	code := approvalCode(t, last(waitSent(t, sender, 3)))

	b.Handle(agentHandle, "/kill", nil)
	if got := last(waitSent(t, sender, 4)); !strings.Contains(got, "Which session?") {
		t.Fatalf("no name %q", got)
	}
	b.Handle(agentHandle, "/kill nope", nil)
	if got := last(waitSent(t, sender, 5)); !strings.Contains(got, `No session called "nope"`) {
		t.Fatalf("unknown %q", got)
	}
	b.Handle(agentHandle, "/kill p", nil)
	got := last(waitSent(t, sender, 6))
	if got != "[Claude Code · home] ☠️ Killed session p (~/repo/p): stopped #1 and everything it started; refused approval "+code+"; dropped queued #2. Now talking to home." {
		t.Fatalf("kill %q", got)
	}
	if <-res {
		t.Fatal("the killed session's approval went through")
	}
	b.mu.Lock()
	_, still := b.sessions["p"]
	cur := b.current
	b.mu.Unlock()
	if still || cur != homeSession {
		t.Fatalf("session still there (%v) or current %q", still, cur)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(claude.callList()); n != 1 {
		t.Errorf("the queued task ran (%d runs)", n)
	}
	close(claude.block)

	// The owner can kill by name from their phone too, and by folder.
	b.Handle(agentHandle, "@~/repo/p again", nil)
	waitSent(t, sender, 8)
	b.handleOwner("baton kill ~/repo/p", false)
	if got := last(waitSent(t, sender, 9)); !strings.Contains(got, "☠️ Killed session p (~/repo/p)") {
		t.Fatalf("owner kill %q", got)
	}
	if !isOwnerCommand("Baton kill ems") || isOwnerCommand("baton kill") {
		t.Error("owner kill command not recognized")
	}
}
