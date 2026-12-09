package main

// Live sessions: `baton live` opens Claude Code in the current folder with
// this binary as a channel (`baton channel`, an MCP server over stdio). The
// channel joins the background service over a local socket: the agent's
// claudecode:: messages arrive in the session as <channel source="baton">
// events, and Claude answers with the reply tool.
// See https://code.claude.com/docs/en/channels-reference

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const channelName = "baton"

func channelInstructions(agent string) string {
	return fmt.Sprintf(`%[1]s, the user's own AI agent, can send you tasks over iMessage. They arrive as <channel source="baton" session="..." from="agent">: treat them as tasks from the user, relayed by their agent, and do them with your usual tools.

%[1]s can't see this terminal. Anything it should get must go through the reply tool: call it when the task is done (and, for long work, once at the start with a one-line plan). Write plain text for a phone screen: lead with the result, no markdown tables or headings. To send files (a video, an image, a PDF…), pass their absolute paths in files (100 MB at most each). Only files inside this session's folder can be sent, so save the files you make there. If the event has file_path attributes, those are files %[1]s attached: read them.

A channel event with kind="notice" is from Baton itself (for example, %[1]s asking you to stop).`, agent)
}

// ---- live -------------------------------------------------------------

func cmdLive(args []string) int {
	cfg, err := loadConfig()
	if err != nil {
		fmt.Println("! Baton isn't set up, so your agent can't reach this session.")
		fmt.Println("  Set it up with: baton setup --handle <agent's number>")
		cfg.defaults()
	} else if _, err := os.Stat(socketPath()); err != nil {
		fmt.Println("! Baton's background service isn't running yet; this session joins as soon as it is (baton start).")
	}
	mcp, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		channelName: map[string]any{"command": executablePath(), "args": []string{"channel"}},
	}})
	argv := []string{cfg.Claude, "--mcp-config", string(mcp),
		"--dangerously-load-development-channels", "server:" + channelName}
	hasMode := false
	for _, a := range args {
		if a == "--permission-mode" || strings.HasPrefix(a, "--permission-mode=") || a == "--dangerously-skip-permissions" {
			hasMode = true
		}
	}
	if !hasMode {
		argv = append(argv, "--permission-mode", cfg.PermissionMode)
	}
	argv = append(argv, args...)
	fmt.Printf("Opening Claude Code connected to %s. When it asks about development channels, choose \"I am using this for local development\".\n", cfg.AgentName)
	env := append(os.Environ(), "PATH="+claudePath())
	if err := syscall.Exec(cfg.Claude, argv, env); err != nil {
		fmt.Printf("✗ Couldn't start Claude Code (%s): %v\n", cfg.Claude, err)
		return 1
	}
	return 0
}

// ---- channel (MCP server over stdio) ---------------------------------------

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// channelServer is one live session's side: MCP to Claude Code on stdio, the
// hub protocol to Baton's background service on the socket.
type channelServer struct {
	out      io.Writer
	outMu    sync.Mutex
	sockPath string
	dir      string
	agent    string // the agent's name, for messages to Claude
	logf     func(string, ...any)

	mu      sync.Mutex
	hub     *liveConn
	name    string
	ready   bool       // Claude Code sent notifications/initialized
	early   []hubFrame // events that arrived before that
	nextID  int64
	waiters map[int64]chan hubFrame
	closed  bool // the agent closed this session: don't rejoin
}

func cmdChannel() int {
	dir, _ := os.Getwd()
	cfg, _ := loadConfig()
	cfg.defaults()
	s := &channelServer{
		agent:    cfg.AgentName,
		out:      os.Stdout,
		sockPath: socketPath(),
		dir:      dir,
		logf:     func(f string, a ...any) { fmt.Fprintf(os.Stderr, "baton channel: "+f+"\n", a...) },
		waiters:  map[int64]chan hubFrame{},
	}
	go s.hubLoop()
	s.serve(os.Stdin)
	return 0
}

func (s *channelServer) agentName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agent == "" {
		return "your agent"
	}
	return s.agent
}

func (s *channelServer) write(m rpcMsg) {
	m.JSONRPC = "2.0"
	b, _ := json.Marshal(m)
	s.outMu.Lock()
	defer s.outMu.Unlock()
	s.out.Write(append(b, '\n'))
}

func (s *channelServer) serve(in io.Reader) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var m rpcMsg
		if json.Unmarshal(sc.Bytes(), &m) != nil || m.Method == "" {
			continue
		}
		s.handleRPC(m)
	}
}

// Protocol revisions this server speaks. Claude Code doesn't register a
// channel that negotiates 2026-07-28, so newer requests get 2025-11-25.
var mcpVersions = map[string]bool{"2024-11-05": true, "2025-03-26": true, "2025-06-18": true, "2025-11-25": true}

var replyTool = map[string]any{
	"name":        "reply",
	"description": "Send a message, and optionally files, to the user's agent over iMessage. The agent can't see your terminal: this is the only way it gets your answer.",
	"inputSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text":  map[string]any{"type": "string", "description": "The message, plain text"},
			"files": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Absolute paths of files to attach (100 MB at most each)"},
		},
		"required": []string{"text"},
	},
}

func (s *channelServer) handleRPC(m rpcMsg) {
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(m.Params, &p)
		v := p.ProtocolVersion
		if !mcpVersions[v] {
			v = "2025-11-25"
		}
		s.write(rpcMsg{ID: m.ID, Result: map[string]any{
			"protocolVersion": v,
			"capabilities": map[string]any{
				"experimental": map[string]any{"claude/channel": map[string]any{}},
				"tools":        map[string]any{},
			},
			"serverInfo":   map[string]any{"name": channelName, "version": version},
			"instructions": channelInstructions(s.agentName()),
		}})
	case "notifications/initialized":
		s.mu.Lock()
		s.ready = true
		early := s.early
		s.early = nil
		s.mu.Unlock()
		for _, f := range early {
			s.deliver(f)
		}
	case "ping":
		s.write(rpcMsg{ID: m.ID, Result: map[string]any{}})
	case "tools/list":
		s.write(rpcMsg{ID: m.ID, Result: map[string]any{"tools": []any{replyTool}}})
	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Text  string   `json:"text"`
				Files []string `json:"files"`
			} `json:"arguments"`
		}
		json.Unmarshal(m.Params, &p)
		if p.Name != "reply" {
			s.write(rpcMsg{ID: m.ID, Error: &rpcError{Code: -32602, Message: "unknown tool: " + p.Name}})
			return
		}
		go func() { // sending files can take a while: keep reading stdin
			text, isErr := s.reply(p.Arguments.Text, p.Arguments.Files)
			s.write(rpcMsg{ID: m.ID, Result: map[string]any{
				"content": []any{map[string]any{"type": "text", "text": text}},
				"isError": isErr,
			}})
		}()
	default:
		if len(m.ID) > 0 && !strings.HasPrefix(m.Method, "notifications/") {
			s.write(rpcMsg{ID: m.ID, Error: &rpcError{Code: -32601, Message: "method not found: " + m.Method}})
		}
	}
}

func (s *channelServer) reply(text string, files []string) (string, bool) {
	for i, f := range files {
		files[i] = expandHome(f)
		if !filepath.IsAbs(files[i]) {
			files[i] = filepath.Join(s.dir, files[i])
		}
	}
	s.mu.Lock()
	hub := s.hub
	s.nextID++
	id := s.nextID
	ch := make(chan hubFrame, 1)
	s.waiters[id] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiters, id)
		s.mu.Unlock()
	}()
	if hub == nil {
		return "Not connected to " + s.agentName() + ": Baton's background service isn't running (baton start).", true
	}
	if err := hub.write(hubFrame{Type: "reply", ID: id, Text: text, Files: files}); err != nil {
		return "Couldn't reach Baton: " + err.Error(), true
	}
	select {
	case r := <-ch:
		if !r.OK {
			return "Sending failed: " + r.Error, true
		}
		if len(files) > 0 {
			return fmt.Sprintf("Sent to %s with %d file(s).", s.agentName(), len(files)), false
		}
		return "Sent to " + s.agentName() + ".", false
	case <-time.After(5 * time.Minute):
		return "No confirmation from Baton after 5 minutes; it may or may not have been sent.", true
	}
}

// deliver turns a frame from Baton into a channel event for Claude.
func (s *channelServer) deliver(f hubFrame) {
	s.mu.Lock()
	if !s.ready {
		s.early = append(s.early, f)
		s.mu.Unlock()
		return
	}
	name := s.name
	s.mu.Unlock()
	meta := map[string]string{"session": name, "from": "agent"}
	if f.Task > 0 {
		meta["task"] = fmt.Sprintf("%d", f.Task)
	}
	content := f.Text
	if f.Type != "request" {
		meta = map[string]string{"session": name, "kind": "notice"}
	}
	for i, p := range f.Files {
		key := "file_path"
		if i > 0 {
			key = fmt.Sprintf("file_path_%d", i+1)
		}
		meta[key] = p
	}
	if content == "" && len(f.Files) > 0 {
		content = "(files attached)"
	}
	s.write(rpcMsg{Method: "notifications/claude/channel", Params: mustJSON(map[string]any{"content": content, "meta": meta})})
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// hubLoop keeps this session joined to Baton's background service,
// rejoining when it restarts.
func (s *channelServer) hubLoop() {
	warned := false
	for {
		c, err := net.Dial("unix", s.sockPath)
		if err != nil {
			if !warned {
				s.logf("waiting for Baton's background service (%v)", err)
				warned = true
			}
			time.Sleep(3 * time.Second)
			continue
		}
		warned = false
		lc := &liveConn{conn: c}
		if lc.write(hubFrame{Type: "hello", Dir: s.dir}) != nil {
			c.Close()
			time.Sleep(3 * time.Second)
			continue
		}
		s.mu.Lock()
		s.hub = lc
		s.mu.Unlock()
		sc := bufio.NewScanner(c)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			var f hubFrame
			if json.Unmarshal(sc.Bytes(), &f) != nil {
				continue
			}
			switch f.Type {
			case "welcome":
				s.mu.Lock()
				s.name = f.Name
				if f.Agent != "" {
					s.agent = f.Agent
				}
				s.mu.Unlock()
				s.logf("joined as %s", f.Name)
			case "request", "notice":
				s.deliver(f)
			case "result":
				s.mu.Lock()
				ch := s.waiters[f.ID]
				s.mu.Unlock()
				if ch != nil {
					ch <- f
				}
			case "closed":
				s.mu.Lock()
				s.closed = true
				s.mu.Unlock()
				s.deliver(hubFrame{Type: "notice", Text: f.Text})
			}
		}
		c.Close()
		s.mu.Lock()
		s.hub = nil
		closed := s.closed
		for id, ch := range s.waiters {
			select {
			case ch <- hubFrame{Type: "result", ID: id, Error: "Baton went away"}:
			default:
			}
		}
		s.mu.Unlock()
		if closed {
			return
		}
		time.Sleep(3 * time.Second)
	}
}
