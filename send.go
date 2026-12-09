package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Sender delivers messages to the agent through Messages.app. Tests use a
// fake; the real one shells out to osascript.
type Sender interface {
	SendText(ctx context.Context, handle, text string) error
	SendFile(ctx context.Context, handle, path string) error
}

// The handle and the text/path always travel as argv, never inside the script.
const sendTextScript = `on run argv
    set theHandle to item 1 of argv
    set theText to item 2 of argv
    tell application "Messages"
        set theService to 1st account whose service type = iMessage
        send theText to participant theHandle of theService
    end tell
end run`

const sendFileScript = `on run argv
    set theHandle to item 1 of argv
    set theFile to POSIX file (item 2 of argv)
    tell application "Messages"
        set theService to 1st account whose service type = iMessage
        send theFile to participant theHandle of theService
    end tell
end run`

// maxFileBytes is iMessage's attachment limit.
const maxFileBytes = 100 << 20

// keepSentFiles is how many sent files stay in the outbox.
const keepSentFiles = 10

type messagesSender struct {
	dir string
}

func newMessagesSender() *messagesSender { return &messagesSender{dir: outboxDir()} }

func osascript(ctx context.Context, script string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/osascript", append([]string{"-e", script}, args...)...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("Messages refused to send: %s", msg)
	}
	return nil
}

func checkHandle(handle string) error {
	if handle == "" {
		return errors.New("no agent handle configured")
	}
	if strings.HasPrefix(handle, "-") {
		return errors.New("invalid agent handle")
	}
	return nil
}

func (s *messagesSender) SendText(ctx context.Context, handle, text string) error {
	if err := checkHandle(handle); err != nil {
		return err
	}
	return osascript(ctx, sendTextScript, handle, text)
}

// SendFile sends any file. Messages only attaches files from a few places,
// so it is copied (an APFS clone when possible) to the outbox first.
func (s *messagesSender) SendFile(ctx context.Context, handle, path string) error {
	if err := checkHandle(handle); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a folder, not a file", path)
	}
	if info.Size() > maxFileBytes {
		return fmt.Errorf("%s is %.0f MB; iMessage takes at most 100 MB", filepath.Base(path), float64(info.Size())/(1<<20))
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	out := filepath.Join(s.dir, fmt.Sprintf("%d-%s", time.Now().UnixNano(), filepath.Base(path)))
	if exec.CommandContext(ctx, "/bin/cp", "-c", path, out).Run() != nil {
		if err := copyFile(path, out); err != nil {
			return err
		}
	}
	pruneDir(s.dir, keepSentFiles)
	return osascript(ctx, sendFileScript, handle, out)
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(to)
		return err
	}
	return out.Close()
}

// pruneDir keeps only the newest `keep` files in dir.
func pruneDir(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type f struct {
		path string
		mod  time.Time
	}
	var files []f
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, f{filepath.Join(dir, e.Name()), info.ModTime()})
	}
	if len(files) <= keep {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].mod.Equal(files[j].mod) {
			return files[i].path > files[j].path
		}
		return files[i].mod.After(files[j].mod)
	})
	for _, x := range files[keep:] {
		os.Remove(x.path)
	}
}
