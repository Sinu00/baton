package main

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestRecentChats(t *testing.T) {
	f := newFixture(t)
	sms := f.exec("INSERT INTO handle (id, service) VALUES ('+15555550199', 'SMS')")
	f.msg(f.other, false, "old one from someone", nil, 0)
	f.msg(f.agent, true, "Can you build a website for my mom's bakery? It should have a menu", nil, 0)
	f.msg(f.agent, false, nil, typedstream("Love that!\nOn it."), 0)
	f.msg(f.agent, false, "Loved a message", nil, 2000) // a tapback is not the last message
	f.exec("INSERT INTO message (text, handle_id, service) VALUES ('a text message', ?, 'SMS')", sms)
	f.exec("UPDATE message SET date = ? WHERE handle_id = ?", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Sub(appleEpoch).Nanoseconds(), f.agent)

	chats, err := f.chatDB.RecentChats(8)
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 2 {
		t.Fatalf("want the two iMessage chats, got %+v", chats)
	}
	if c := chats[0]; c.Handle != agentHandle || c.Last != "Love that! On it." || c.FromMe || c.At.Year() != 2026 {
		t.Errorf("newest chat: %+v", c)
	}
	if c := chats[1]; c.Handle != "someone@example.com" || c.Last != "old one from someone" {
		t.Errorf("second chat: %+v", c)
	}
	f.msg(f.other, true, strings.Repeat("long ", 30), nil, 0)
	chats, _ = f.chatDB.RecentChats(1)
	if len(chats) != 1 || chats[0].Handle != "someone@example.com" || !chats[0].FromMe || len([]rune(chats[0].Last)) != 45 {
		t.Errorf("limit and cut: %+v", chats)
	}
}

func TestPickChat(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	chats := []ChatInfo{{Handle: "+15555550100", Last: "hello", At: now.Add(-2 * time.Minute)}, {Handle: "a@example.com", FromMe: true, Last: "hi"}}
	var out bytes.Buffer
	if got := pickChat(bufio.NewReader(strings.NewReader("x\n9\n2\n")), &out, chats, now); got != "a@example.com" {
		t.Errorf("picked %q", got)
	}
	if s := out.String(); !strings.Contains(s, `1. +15555550100   them: "hello"   2 min ago`) || !strings.Contains(s, `2. a@example.com   you: "hi"`) {
		t.Errorf("list:\n%s", s)
	}
	if got := pickChat(bufio.NewReader(strings.NewReader("q\n")), &out, chats, now); got != "" {
		t.Errorf("q picked %q", got)
	}
	if got := pickChat(bufio.NewReader(strings.NewReader("")), &out, chats, now); got != "" {
		t.Errorf("end of input picked %q", got)
	}
	out.Reset()
	printChats(&out, chats, false, now)
	if s := out.String(); strings.Contains(s, "hello") || !strings.Contains(s, "1. +15555550100   2 min ago") {
		t.Errorf("list without text:\n%s", s)
	}
}
