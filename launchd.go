package main

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const launchLabel = "dev.baton.agent"

func plistPath() string {
	return filepath.Join(homeDir(), "Library", "LaunchAgents", launchLabel+".plist")
}

func launchDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func xmlEscape(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// plistContent is the LaunchAgent: [binary, run], RunAtLoad, KeepAlive, logs
// to ~/.baton/baton.log.
func plistContent(binary, logFile string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>run</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`, launchLabel, xmlEscape(binary), xmlEscape(logFile), xmlEscape(logFile))
}

// installLaunchAgent writes the plist and (re)loads it.
func installLaunchAgent(binary string) error {
	if err := os.MkdirAll(filepath.Dir(plistPath()), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(appDir(), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(plistPath(), []byte(plistContent(binary, logPath())), 0o644); err != nil {
		return err
	}
	bootout()
	var lastErr error
	for i := 0; i < 10; i++ { // bootout finishes asynchronously; bootstrap can fail briefly
		out, err := exec.Command("/bin/launchctl", "bootstrap", launchDomain(), plistPath()).CombinedOutput()
		if err == nil {
			return nil
		}
		lastErr = fmt.Errorf("launchctl bootstrap: %s", strings.TrimSpace(string(out)))
		time.Sleep(500 * time.Millisecond)
	}
	return lastErr
}

func bootout() {
	exec.Command("/bin/launchctl", "bootout", launchDomain()+"/"+launchLabel).Run()
}

func launchAgentLoaded() bool {
	return exec.Command("/bin/launchctl", "print", launchDomain()+"/"+launchLabel).Run() == nil
}

func restartLaunchAgent() error {
	out, err := exec.Command("/bin/launchctl", "kickstart", "-k", launchDomain()+"/"+launchLabel).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s", strings.TrimSpace(string(out)))
	}
	return nil
}

// underLaunchd reports whether this process was started by our LaunchAgent.
func underLaunchd() bool {
	return os.Getenv("XPC_SERVICE_NAME") == launchLabel
}

func uninstallLaunchAgent() error {
	bootout()
	if err := os.Remove(plistPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
