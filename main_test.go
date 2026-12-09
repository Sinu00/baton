package main

import (
	"strings"
	"testing"
)

func TestIntroText(t *testing.T) {
	got := introText("Instinct")
	if !strings.HasPrefix(got, "Hey Instinct,") || strings.Contains(got, "{AGENT}") || !strings.Contains(got, "claudecode:: /sessions") {
		t.Fatalf("intro: %.80q", got)
	}
	if !strings.HasPrefix(introText("your agent"), "Hey there,") {
		t.Error("default name not replaced")
	}
}

func TestPlistEscapes(t *testing.T) {
	p := plistContent("/Users/a&b/.baton/baton", "/tmp/log")
	if !strings.Contains(p, "/Users/a&amp;b/.baton/baton") || !strings.Contains(p, "<string>dev.baton.agent</string>") {
		t.Fatal(p)
	}
}

func TestSystemPromptNamesAgent(t *testing.T) {
	if p := systemPrompt("Instinct"); !strings.Contains(p, "come from Instinct") || !strings.Contains(p, "SEND_FILE:") {
		t.Fatal(p)
	}
	if c := channelInstructions("Instinct"); !strings.HasPrefix(c, "Instinct, the user's own AI agent") {
		t.Fatal(c)
	}
}
