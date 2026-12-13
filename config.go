package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
)

// Config is ~/.baton/config.json, written by `baton setup`.
type Config struct {
	Handles        []string `json:"handles"`              // who may use it: the agent's phone number or email, as Messages shows it
	AgentName      string   `json:"agent_name"`           // what to call the agent in messages to Claude ("Instinct")
	Dir            string   `json:"dir"`                  // the home session's folder; relative /open paths start here (default ~/repo)
	Claude         string   `json:"claude"`               // path to the claude binary
	PermissionMode string   `json:"permission_mode"`      // passed to --permission-mode
	TimeoutMin     int      `json:"timeout_min"`          // per task; 0 means the default (180)
	MaxPerHour     int      `json:"max_per_hour"`         // loop guard; 0 means the default (60), -1 means no limit
	Approvals      string   `json:"approvals"`            // "risky" (default): risky actions wait for the owner's OK from their own phone; "off"
	SendIntro      bool     `json:"send_intro,omitempty"` // setup asked the service to text the welcome message to the agent; cleared once tried
}

func (c *Config) defaults() {
	if c.AgentName == "" {
		c.AgentName = "your agent"
	}
	if c.Dir == "" {
		c.Dir = defaultDir()
	}
	if c.Claude == "" {
		c.Claude = findClaude()
	}
	if c.PermissionMode == "" {
		c.PermissionMode = "bypassPermissions"
	}
	if c.TimeoutMin <= 0 {
		c.TimeoutMin = 180
	}
	if c.MaxPerHour == 0 {
		c.MaxPerHour = 60
	}
	if c.Approvals == "" {
		c.Approvals = approvalsRisky
	}
}

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return "/"
	}
	return h
}

// defaultDir is the home session's folder unless setup is given --dir: a
// folder for projects, not the whole home folder.
func defaultDir() string { return filepath.Join(homeDir(), "repo") }

func appDir() string          { return filepath.Join(homeDir(), ".baton") }
func installedBinary() string { return filepath.Join(appDir(), "baton") }
func configPath() string      { return filepath.Join(appDir(), "config.json") }
func statePath() string       { return filepath.Join(appDir(), "sessions.json") }
func cursorPath() string      { return filepath.Join(appDir(), "cursor.json") }
func accessPath() string      { return filepath.Join(appDir(), "access.json") }
func chatsPath() string       { return filepath.Join(appDir(), "chats.json") }
func introPath() string       { return filepath.Join(appDir(), "intro.json") }
func logPath() string         { return filepath.Join(appDir(), "baton.log") }
func chatDBPath() string      { return filepath.Join(homeDir(), "Library", "Messages", "chat.db") }

// outboxDir is where files are copied before Messages sends them: it only
// attaches files from a few places, ~/Pictures among them.
func outboxDir() string { return filepath.Join(homeDir(), "Pictures", "Baton") }

func socketPath() string {
	if p := os.Getenv("BATON_SOCK"); p != "" {
		return p
	}
	return filepath.Join(appDir(), "baton.sock")
}

// expandHome turns a leading "~" into the home directory (attachment.filename
// in chat.db is stored as "~/Library/Messages/Attachments/...").
func expandHome(p string) string {
	if p == "~" {
		return homeDir()
	}
	if len(p) > 1 && p[0] == '~' && p[1] == '/' {
		return filepath.Join(homeDir(), p[2:])
	}
	return p
}

func loadConfig() (Config, error) {
	var c Config
	b, err := os.ReadFile(configPath())
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	c.defaults()
	return c, nil
}

func writeJSON0600(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// findClaude looks for the claude binary where installers put it; the
// LaunchAgent's PATH is minimal, so PATH alone isn't enough.
func findClaude() string {
	for _, p := range []string{
		filepath.Join(homeDir(), ".local", "bin", "claude"),
		filepath.Join(homeDir(), ".claude", "local", "claude"),
		"/opt/homebrew/bin/claude",
		"/usr/local/bin/claude",
	} {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath("claude"); err == nil {
		return p
	}
	return "claude"
}
