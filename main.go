// Command baton lets an AI agent that texts you on iMessage use Claude Code on
// your Mac. See README.md.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

const usage = `baton lets your AI agent use Claude Code on this Mac over iMessage.
Your agent texts "claudecode:: <task>"; Claude Code runs here and texts the answer (and files) back.

Usage:
  baton setup [options]        set up: asks which iMessage chat is your agent, and can text it the welcome message
  baton intro                  print the message that teaches your agent to use Baton
  baton live [claude options]  open Claude Code in this folder, connected to your agent
  baton status                 show settings, sessions, tasks and whether Messages is readable
  baton logs                   follow the log
  baton stop | start           stop or start the background service
  baton uninstall              stop Baton and remove ~/.baton
  baton version

Options for setup:
  --handle H               your agent's phone number or email, as Messages shows it (repeat for several);
                           without it, setup lists your recent iMessage chats and asks which one is the agent
  --pick                   choose the agent again from the list
  --send-intro             text the welcome message (baton intro) to the agent from your Messages
  --name NAME              your agent's name, used in messages to Claude (default "your agent")
  --dir PATH               the home session's folder, where relative /open paths start (default ~/repo, created if missing)
  --permission-mode MODE   Claude Code's permission mode (default bypassPermissions: full access, no prompts)
  --claude PATH            the claude binary (found automatically)
  --timeout MINUTES        stop a background task after this long (default 180)
  --max-per-hour N         pause after N requests in an hour, to stop runaway loops (default 60; -1: no limit)
  --approvals risky|off    risky (default): deleting outside the session's folder, force-pushing, touching secrets
                           and similar actions wait until you text "approve <code>" from your own phone

From your own phone, in the chat with your agent: "approve 1234" / "deny 1234" answers an approval,
"baton stop" stops everything and pauses Baton, "baton start" resumes, "baton status" shows what's going on.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	args := os.Args[2:]
	var code int
	switch os.Args[1] {
	case "setup":
		code = cmdSetup(args)
	case "intro":
		code = cmdIntro()
	case "live":
		code = cmdLive(args)
	case "status":
		code = cmdStatus()
	case "logs", "log":
		code = cmdLogs()
	case "start":
		code = cmdStart()
	case "stop":
		code = cmdStop()
	case "uninstall":
		code = cmdUninstall()
	case "run": // what the background service runs
		code = cmdRun()
	case "channel": // what `live` runs inside Claude Code
		code = cmdChannel()
	case "gate": // Claude Code's PreToolUse hook in background sessions
		code = cmdGate()
	case "version", "--version", "-v":
		fmt.Println(version)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		code = 2
	}
	os.Exit(code)
}

func executablePath() string {
	p, err := os.Executable()
	if err != nil {
		return installedBinary()
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return p
}

func mark(ok bool) string {
	if ok {
		return "✓"
	}
	return "✗"
}

// ---- run ---------------------------------------------------------------

func cmdRun() int {
	logger := log.New(os.Stdout, "", log.LstdFlags)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := loadConfig()
	if err != nil {
		logger.Printf("not set up (%v). Run: baton setup", err)
		if underLaunchd() { // KeepAlive would restart us in a loop: wait for setup to replace us
			<-ctx.Done()
		}
		return 1
	}
	if len(cfg.Handles) == 0 { // setup is asking which chat is the agent: list the chats for it, relay nothing
		logger.Printf("baton %s waiting for setup to choose the agent", version)
		go reportAccess(ctx)
		go reportChats(ctx)
		<-ctx.Done()
		return 0
	}
	os.Remove(chatsPath())
	logger.Printf("baton %s starting", version)
	go reportAccess(ctx)
	b := &Bridge{Config: cfg, DB: ChatDB{Path: chatDBPath()}, Sender: newMessagesSender(), Logger: logger, SocketPath: socketPath(), GateCommand: executablePath()}
	b.Start(ctx)
	if cfg.SendIntro {
		go sendIntro(ctx, cfg, b.Sender, logger)
	}
	<-ctx.Done()
	logger.Printf("stopped")
	return 0
}

// reportAccess records whether the background service can read chat.db, so
// `setup` and `status` (running in Terminal, with Terminal's permissions) can
// tell.
func reportAccess(ctx context.Context) {
	db := ChatDB{Path: chatDBPath()}
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		b, _ := json.Marshal(map[string]any{"messages_access": db.Readable() == nil, "at": time.Now().UTC().Format(time.RFC3339)})
		tmp := accessPath() + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			os.Rename(tmp, accessPath())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// backgroundAccess returns what the background service last reported, if it
// reported after `since`.
func backgroundAccess(since time.Time) (access, reported bool) {
	info, err := os.Stat(accessPath())
	if err != nil || info.ModTime().Before(since) {
		return false, false
	}
	b, err := os.ReadFile(accessPath())
	if err != nil {
		return false, false
	}
	var v struct {
		MessagesAccess bool `json:"messages_access"`
	}
	if json.Unmarshal(b, &v) != nil {
		return false, false
	}
	return v.MessagesAccess, true
}

// ---- setup -------------------------------------------------------------

func cmdSetup(args []string) int {
	cfg, err := loadConfig()
	if err != nil && !os.IsNotExist(err) {
		fmt.Printf("✗ Couldn't read %s: %v\n", configPath(), err)
		return 1
	}
	var handles []string
	var pick, intro bool
	for i := 0; i < len(args); i++ {
		flag, val := args[i], ""
		switch flag {
		case "--pick":
			pick = true
			continue
		case "--send-intro":
			intro = true
			continue
		}
		if k, v, ok := strings.Cut(flag, "="); ok && strings.HasPrefix(flag, "--") {
			flag, val = k, v
		} else if i+1 < len(args) {
			val = args[i+1]
			i++
		} else {
			fmt.Fprintf(os.Stderr, "%s needs a value\n\n%s", flag, usage)
			return 2
		}
		var n int
		switch flag {
		case "--handle":
			for _, h := range strings.Split(val, ",") {
				if h = strings.TrimSpace(h); h != "" {
					handles = append(handles, h)
				}
			}
		case "--name":
			cfg.AgentName = strings.TrimSpace(val)
		case "--dir":
			abs, err := filepath.Abs(expandHome(val))
			if err != nil {
				fmt.Fprintf(os.Stderr, "--dir: %v\n", err)
				return 2
			}
			cfg.Dir = abs
		case "--permission-mode":
			cfg.PermissionMode = val
		case "--claude":
			cfg.Claude = expandHome(val)
		case "--timeout":
			if _, err := fmt.Sscan(val, &n); err != nil || n <= 0 {
				fmt.Fprintf(os.Stderr, "--timeout takes minutes, like 180\n")
				return 2
			}
			cfg.TimeoutMin = n
		case "--approvals":
			if val != approvalsRisky && val != approvalsOff {
				fmt.Fprintf(os.Stderr, "--approvals takes risky or off\n")
				return 2
			}
			cfg.Approvals = val
		case "--max-per-hour":
			if _, err := fmt.Sscan(val, &n); err != nil || n == 0 || n < -1 {
				fmt.Fprintf(os.Stderr, "--max-per-hour takes a number, or -1 for no limit\n")
				return 2
			}
			cfg.MaxPerHour = n
		default:
			fmt.Fprintf(os.Stderr, "unexpected argument %q\n\n%s", args[i], usage)
			return 2
		}
	}
	if len(handles) > 0 {
		cfg.Handles = handles
	}
	if pick {
		cfg.Handles = nil
	}
	pairing := len(cfg.Handles) == 0
	cfg.SendIntro = false
	for _, h := range cfg.Handles {
		if strings.HasPrefix(h, "-") {
			fmt.Fprintf(os.Stderr, "%q isn't a phone number or email\n", h)
			return 2
		}
	}
	cfg.defaults()

	fmt.Printf("Baton %s\n\n", version)
	if info, err := os.Stat(cfg.Dir); os.IsNotExist(err) {
		if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
			fmt.Printf("✗ Couldn't create %s: %v\n", cfg.Dir, err)
			return 1
		}
		fmt.Printf("✓ Created %s for the home session\n", tildePath(cfg.Dir))
	} else if err != nil || !info.IsDir() {
		fmt.Printf("✗ %s is not a folder\n", cfg.Dir)
		return 1
	}
	if _, err := exec.LookPath(cfg.Claude); err != nil {
		fmt.Printf("✗ Can't find Claude Code (%s). Install it from https://claude.com/claude-code, or pass --claude /path/to/claude\n", cfg.Claude)
		return 1
	}
	fmt.Printf("✓ Claude Code: %s\n", cfg.Claude)
	if err := writeJSON0600(configPath(), cfg); err != nil {
		fmt.Printf("✗ Couldn't save settings: %v\n", err)
		return 1
	}
	fmt.Printf("✓ Saved settings in %s\n", tildePath(configPath()))

	bin, err := installSelf()
	if err != nil {
		fmt.Printf("✗ Couldn't copy Baton to %s: %v\n", tildePath(installedBinary()), err)
		return 1
	}
	if link := linkOnPath(bin); link != "" {
		fmt.Printf("✓ You can type baton anywhere (%s)\n", tildePath(link))
	}
	start := time.Now()
	if err := installLaunchAgent(bin); err != nil {
		fmt.Printf("✗ Couldn't start the background service: %v\n", err)
		return 1
	}
	fmt.Println("✓ Background service started (it also starts when you log in)")

	if !waitForAccess(bin, start) {
		fmt.Println("\n! Baton still can't read Messages.")
		fmt.Printf("  Add %s under Full Disk Access, then run: baton status\n", tildePath(bin))
		return 1
	}
	fmt.Println("✓ Baton can read Messages")
	if pairing {
		chats, ok := waitForChats(start, 15*time.Second)
		if !ok || len(chats) == 0 {
			fmt.Println("\n! No iMessage chats found on this Mac yet (Baton ignores SMS).")
			fmt.Println("  Text your agent once from the Messages app on this Mac, then run: " + tildePath(bin) + " setup")
			return 1
		}
		tty := openTTY()
		if tty == nil { // another program is running setup: it asks its user, then runs setup again with the answer
			fmt.Println("\nLast step: choose which chat is the AI agent. Recent iMessage chats on this Mac, newest first:")
			printChats(os.Stdout, chats, false, time.Now())
			fmt.Println("\nAsk the user which one is their agent and what it is called, then run:")
			fmt.Printf("  %s setup --handle <number or email from the list> --name <agent's name> --send-intro\n", tildePath(bin))
			fmt.Println("(--send-intro texts the welcome message to the agent from the user's Messages: ask them first.)")
			return 0
		}
		defer tty.Close()
		in := bufio.NewReader(tty)
		h := pickChat(in, tty, chats, time.Now())
		if h == "" {
			fmt.Println("\nNo agent chosen. Run " + tildePath(bin) + " setup when you're ready.")
			return 1
		}
		cfg.Handles = []string{h}
		if cfg.AgentName == "your agent" {
			if name := ask(in, tty, "What is your agent called? (Enter to skip): "); name != "" {
				cfg.AgentName = name
			}
		}
		if !intro {
			a := strings.ToLower(ask(in, tty, fmt.Sprintf("Text the welcome message to %s now, so it knows how to use Baton? [Y/n]: ", h)))
			intro = a == "" || a == "y" || a == "yes"
		}
	} else {
		for _, h := range cfg.Handles {
			if ok, err := (ChatDB{Path: chatDBPath()}).HasHandle(h); err == nil && !ok {
				fmt.Printf("! No iMessage conversation with %s on this Mac yet (Baton ignores SMS). Text it once from the Messages app.\n", h)
			}
		}
	}
	if pairing || intro {
		cfg.SendIntro = intro
		sent := time.Now()
		if err := writeJSON0600(configPath(), cfg); err != nil {
			fmt.Printf("✗ Couldn't save settings: %v\n", err)
			return 1
		}
		if err := restartLaunchAgent(); err != nil {
			fmt.Printf("✗ Couldn't restart the background service: %v\n", err)
			return 1
		}
		if intro {
			fmt.Println("\nSending the welcome message. If macOS asks to let Baton control Messages, click OK.")
			switch ok, reported, errText := waitForIntro(sent, 90*time.Second); {
			case ok:
				fmt.Printf("✓ Welcome message sent to %s\n", cfg.Handles[0])
			case reported:
				fmt.Printf("! Couldn't send it (%s). Run: baton intro   and send that message to your agent yourself.\n", errText)
				intro = false
			default:
				fmt.Println("! Still waiting for Messages. If nothing arrives, run: baton intro   and send that message yourself.")
				intro = false
			}
		}
	}

	fmt.Printf("\nAll set: %s (%s) can now use Claude Code on this Mac (%s).\n", cfg.AgentName, strings.Join(cfg.Handles, ", "), cfg.PermissionMode)
	if cfg.Approvals != approvalsOff {
		fmt.Println("Risky actions wait for your OK: reply \"approve <code>\" from your own phone in the chat with your agent.")
		fmt.Println("Texting \"baton stop\" there stops everything; \"baton start\" resumes.")
	}
	fmt.Println("\nNext:")
	if intro {
		fmt.Println("  1. Ask your agent for something, like: \"use Claude Code to list the files on my Desktop\".")
		fmt.Println("  2. To watch a session, open one in any project with: baton live")
	} else {
		fmt.Println("  1. Run: baton intro   and send that message to your agent, so it knows how to use Baton.")
		fmt.Println("  2. The first reply makes macOS ask to let Baton control Messages: click OK.")
		fmt.Println("  3. To watch a session, open one in any project with: baton live")
	}
	return 0
}

// installSelf copies this binary to ~/.baton/baton, the path the background
// service runs and Full Disk Access is granted to. It replaces the file with a
// rename: writing over a running signed binary gets it killed.
func installSelf() (string, error) {
	src, dst := executablePath(), installedBinary()
	if src == dst {
		return dst, nil
	}
	if err := os.MkdirAll(appDir(), 0o700); err != nil {
		return "", err
	}
	tmp := dst + ".new"
	os.Remove(tmp)
	if exec.Command("/bin/cp", src, tmp).Run() != nil {
		if err := copyFile(src, tmp); err != nil {
			return "", err
		}
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", err
	}
	return dst, os.Rename(tmp, dst)
}

// linkOnPath links ~/.local/bin/baton (where Claude Code's own installer puts
// claude, so usually on PATH) to the installed binary.
func linkOnPath(bin string) string {
	dir := filepath.Join(homeDir(), ".local", "bin")
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return ""
	}
	link := filepath.Join(dir, "baton")
	if cur, err := os.Readlink(link); err == nil && cur == bin {
		return link
	}
	if info, err := os.Lstat(link); err == nil && info.Mode()&os.ModeSymlink == 0 {
		return "" // a real file of someone else's: leave it
	}
	os.Remove(link)
	if os.Symlink(bin, link) != nil {
		return ""
	}
	return link
}

// waitForAccess checks whether chat.db is readable by the background
// service, walking the user through Full Disk Access when it isn't.
func waitForAccess(bin string, since time.Time) bool {
	check := func() (ok, reported bool) { return backgroundAccess(since) }
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if ok, reported := check(); reported {
			if ok {
				return true
			}
			break
		}
	}
	fmt.Println()
	fmt.Println("One more step: let Baton read your Messages.")
	fmt.Println("  1. System Settings → Privacy & Security → Full Disk Access opens now")
	fmt.Printf("  2. Click +, and add %s\n", tildePath(bin))
	fmt.Println("     (a Finder window shows it: drag it into the list, or press ⌘⇧G in the file picker and paste ~/.baton)")
	fmt.Println("  3. Make sure its switch is on")
	exec.Command("/usr/bin/open", "x-apple.systempreferences:com.apple.settings.PrivacySecurity.extension?Privacy_AllFiles").Run()
	exec.Command("/usr/bin/open", "-R", bin).Run()
	fmt.Println("\nWaiting for access (up to 5 minutes, Ctrl-C to stop)…")
	for deadline := time.Now().Add(5 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		if ok, _ := check(); ok {
			restartLaunchAgent() // start watching right away
			return true
		}
	}
	return false
}

// ---- intro -------------------------------------------------------------

func cmdIntro() int {
	cfg, err := loadConfig()
	if err != nil {
		cfg.defaults()
	}
	fmt.Println(introText(cfg.AgentName))
	return 0
}

// ---- status / logs / start / stop / uninstall --------------------------

func cmdStatus() int {
	fmt.Printf("Baton %s (%s)\n\n", version, tildePath(executablePath()))
	cfg, err := loadConfig()
	if err != nil {
		fmt.Printf("✗ Not set up. Run: baton setup\n")
		return 1
	}
	limit := fmt.Sprintf("%d requests an hour", cfg.MaxPerHour)
	if cfg.MaxPerHour < 0 {
		limit = "no hourly limit"
	}
	if len(cfg.Handles) == 0 {
		fmt.Println("✗ No agent chosen yet. Run: baton setup")
		return 1
	}
	fmt.Printf("Agent: %s (%s)\n", cfg.AgentName, strings.Join(cfg.Handles, ", "))
	approvals := "risky actions wait for your OK (approve <code> from your phone)"
	if cfg.Approvals == approvalsOff {
		approvals = "off"
	}
	fmt.Printf("Home folder: %s\nClaude Code: %s\nPermissions: %s\nApprovals: %s\nLimits: %d min a task, %s\n\n",
		tildePath(cfg.Dir), cfg.Claude, cfg.PermissionMode, approvals, cfg.TimeoutMin, limit)
	fmt.Printf("%s Background service running\n", mark(launchAgentLoaded()))
	if ok, reported := backgroundAccess(time.Now().Add(-time.Minute)); reported {
		fmt.Printf("%s Messages readable by the background service\n", mark(ok))
	} else {
		fmt.Println("? The background service hasn't reported in the last minute")
	}
	var st bridgeState
	data, _ := os.ReadFile(statePath())
	json.Unmarshal(data, &st)
	if st.Paused {
		fmt.Println("⏸ Paused from your phone: text \"baton start\" in the chat with your agent to resume")
	}
	if len(st.Sessions) > 0 {
		fmt.Println("\nBackground sessions (* is current):")
		for _, s := range st.Sessions {
			m := " "
			if s.Name == st.Current {
				m = "*"
			}
			resume := ""
			if s.ClaudeID != "" {
				resume = fmt.Sprintf("   open it here: cd %q && claude --resume %s", s.Dir, s.ClaudeID)
			}
			fmt.Printf(" %s %s: %s%s\n", m, s.Name, tildePath(s.Dir), resume)
		}
	}
	if len(st.Tasks) > 0 {
		fmt.Println("\nTasks:")
		for _, j := range st.Tasks {
			fmt.Printf("   #%d %s, %s: %s\n", j.ID, j.Session, j.State, j.snippet())
		}
	}
	fmt.Printf("\nLog: %s (baton logs)\n", tildePath(logPath()))
	return 0
}

func cmdLogs() int {
	if err := syscall.Exec("/usr/bin/tail", []string{"tail", "-n", "50", "-F", logPath()}, os.Environ()); err != nil {
		fmt.Printf("✗ %v\n", err)
		return 1
	}
	return 0
}

func cmdStart() int {
	if _, err := loadConfig(); err != nil {
		fmt.Println("✗ Not set up. Run: baton setup")
		return 1
	}
	if err := installLaunchAgent(installedBinary()); err != nil {
		fmt.Printf("✗ Couldn't start the background service: %v\n", err)
		return 1
	}
	fmt.Println("✓ Started. Your agent's claudecode:: messages go to Claude Code again.")
	return 0
}

func cmdStop() int {
	// Removing the plist keeps it stopped across logins too; start writes it again.
	if err := uninstallLaunchAgent(); err != nil {
		fmt.Printf("✗ Couldn't stop the background service: %v\n", err)
		return 1
	}
	fmt.Println("✓ Stopped until you run baton start. Your agent's claudecode:: messages are ignored meanwhile.")
	return 0
}

func cmdUninstall() int {
	if err := uninstallLaunchAgent(); err != nil {
		fmt.Printf("✗ Couldn't remove the background service: %v\n", err)
		return 1
	}
	fmt.Println("✓ Background service stopped and removed")
	link := filepath.Join(homeDir(), ".local", "bin", "baton")
	if cur, err := os.Readlink(link); err == nil && cur == installedBinary() {
		os.Remove(link)
	}
	if err := os.RemoveAll(appDir()); err != nil {
		fmt.Printf("✗ Couldn't remove ~/.baton: %v\n", err)
		return 1
	}
	fmt.Println("✓ Removed ~/.baton")
	fmt.Println("  Remove Baton from System Settings → Privacy & Security → Full Disk Access too.")
	return 0
}
