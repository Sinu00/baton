package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

// Pairing is how `baton setup` finds the agent without being told its number:
// the background service (the process with Full Disk Access) lists the recent
// iMessage chats in ~/.baton/chats.json while no agent is chosen, setup shows
// them, and the user picks one.

// ChatInfo is one recent iMessage conversation.
type ChatInfo struct {
	Handle string    `json:"handle"`
	Last   string    `json:"last"` // start of the newest message
	At     time.Time `json:"at"`
	FromMe bool      `json:"from_me"`
}

const maxChatChoices = 8

// reportChats keeps chats.json fresh until the service is restarted with an
// agent chosen.
func reportChats(ctx context.Context) {
	db := ChatDB{Path: chatDBPath()}
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		if chats, err := db.RecentChats(maxChatChoices); err == nil {
			writeJSON0600(chatsPath(), map[string]any{"at": time.Now().UTC(), "chats": chats})
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// waitForChats returns the list the service wrote after since.
func waitForChats(since time.Time, wait time.Duration) ([]ChatInfo, bool) {
	for deadline := time.Now().Add(wait); ; time.Sleep(500 * time.Millisecond) {
		if info, err := os.Stat(chatsPath()); err == nil && !info.ModTime().Before(since) {
			var v struct {
				Chats []ChatInfo `json:"chats"`
			}
			if b, err := os.ReadFile(chatsPath()); err == nil && json.Unmarshal(b, &v) == nil {
				return v.Chats, true
			}
		}
		if time.Now().After(deadline) {
			return nil, false
		}
	}
}

func ago(t time.Time, now time.Time) string {
	d := now.Sub(t)
	switch {
	case t.IsZero() || d < 0:
		return ""
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}

// printChats lists the chats. Message text is shown only when a person is
// choosing at the keyboard, not when another program reads the output.
func printChats(w io.Writer, chats []ChatInfo, withText bool, now time.Time) {
	for i, c := range chats {
		line := fmt.Sprintf("  %d. %s", i+1, c.Handle)
		if withText && c.Last != "" {
			who := "them"
			if c.FromMe {
				who = "you"
			}
			line += fmt.Sprintf("   %s: %q", who, c.Last)
		}
		if a := ago(c.At, now); a != "" {
			line += "   " + a
		}
		fmt.Fprintln(w, line)
	}
}

// pickChat asks which chat is the agent. It returns "" when the user quits.
func pickChat(in *bufio.Reader, out io.Writer, chats []ChatInfo, now time.Time) string {
	fmt.Fprintln(out, "\nWhich chat is your AI agent?")
	printChats(out, chats, true, now)
	for tries := 0; tries < 5; tries++ {
		fmt.Fprintf(out, "Type a number 1-%d (q to quit): ", len(chats))
		line, err := in.ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "q" || (err != nil && line == "") {
			return ""
		}
		if n, err := strconv.Atoi(line); err == nil && n >= 1 && n <= len(chats) {
			return chats[n-1].Handle
		}
	}
	return ""
}

func ask(in *bufio.Reader, out io.Writer, question string) string {
	fmt.Fprint(out, question)
	line, _ := in.ReadString('\n')
	return strings.TrimSpace(line)
}

// openTTY opens the terminal for questions: stdin is the download when the
// installer runs as `curl … | bash`. It returns nil when nobody is at a
// keyboard (another program is running setup).
func openTTY() *os.File {
	if os.Getenv("BATON_NO_TTY") != "" {
		return nil
	}
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	return f
}

// sendIntro is run by the background service when setup asked for it: it
// texts the welcome message to the agent from the owner's Messages, records
// how it went for setup to read, and clears the request.
func sendIntro(ctx context.Context, cfg Config, s Sender, logger *log.Logger) {
	res := map[string]any{"ok": true, "at": time.Now().UTC()}
	if err := s.SendText(ctx, cfg.Handles[0], introText(cfg.AgentName)); err != nil {
		res["ok"], res["error"] = false, err.Error()
		logger.Printf("couldn't send the welcome message: %v", err)
	} else {
		logger.Printf("sent the welcome message to %s", cfg.Handles[0])
	}
	if cur, err := loadConfig(); err == nil && cur.SendIntro {
		cur.SendIntro = false
		writeJSON0600(configPath(), cur)
	}
	writeJSON0600(introPath(), res)
}

// waitForIntro reports how the service's welcome message went.
func waitForIntro(since time.Time, wait time.Duration) (ok, reported bool, errText string) {
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(time.Second) {
		info, err := os.Stat(introPath())
		if err != nil || info.ModTime().Before(since) {
			continue
		}
		var v struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if b, err := os.ReadFile(introPath()); err == nil && json.Unmarshal(b, &v) == nil {
			return v.OK, true, v.Error
		}
	}
	return false, false, ""
}
