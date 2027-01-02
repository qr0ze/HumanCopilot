// MCP stdio server: newline-delimited JSON-RPC with the one tool agents already know.
// Stdout is the protocol. Each call waits on its own goroutine so pings and cancellation work.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	defaultTimeout = 30 * time.Minute
	maxTimeout     = 24 * time.Hour
	progressEvery  = 20 * time.Second
	toolName       = "interactive_feedback"
)

const toolDescription = `Ask the human operator, and wait for the answer. Use it ONLY for a real blocker: a fact only they know, a physical action or an authorization you cannot obtain yourself. Exhaust your own tools first, make routine decisions yourself, and never ask for testing, sign-off or screenshots.

The operator has not read this conversation. Open with 1-2 lines saying what is needed, which routes you tried and what the answer unlocks. Never include secrets.

Modes: checklist (1-5 numbered lines, one action each, naming the window or device and what should change), choice (2-12 options with value, label and a hint giving the cost; recommend one), text (free reply), ack (confirmation only). Without a mode, options mean choice and numbered lines mean checklist.

NOT DONE, a decline and a timeout are never approval and never a pass. Record the step as unverified, continue other work and do not repeat the request.`

var toolSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "description": "The self-contained request, up to 6000 bytes"},
    "mode": {"type": "string", "enum": ["checklist", "text", "choice", "ack"]},
    "options": {"type": "array", "maxItems": 12, "items": {"type": "object", "properties": {
      "value": {"type": "string"}, "label": {"type": "string"}, "hint": {"type": "string"}},
      "required": ["value", "label"], "additionalProperties": false}},
    "timeout": {"type": "integer", "minimum": 30, "maximum": 86400, "description": "Seconds to wait, default 1800"}
  },
  "required": ["summary"],
  "additionalProperties": false
}`)

type rpc struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type server struct {
	transport Transport
	label     string
	out       io.Writer
	write     sync.Mutex
	lock      sync.Mutex
	open      map[string]context.CancelFunc
	calls     sync.WaitGroup
	client    string
}

type object = map[string]any

func (s *server) send(v object) {
	v["jsonrpc"] = "2.0"
	s.write.Lock()
	defer s.write.Unlock()
	s.out.Write(encode(v))
}

func (s *server) fail(id json.RawMessage, code int, message string) {
	s.send(object{"id": id, "error": object{"code": code, "message": message}})
}

func (s *server) serve(ctx context.Context, in io.Reader) error {
	ctx, stop := context.WithCancel(ctx)
	s.open = map[string]context.CancelFunc{}
	lines := bufio.NewScanner(in)
	lines.Buffer(nil, maxMessage)
	for lines.Scan() {
		if len(lines.Bytes()) == 0 {
			continue
		}
		var m rpc
		if err := json.Unmarshal(lines.Bytes(), &m); err != nil {
			s.fail(json.RawMessage("null"), -32700, "Parse error")
			continue
		}
		s.handle(ctx, m)
	}
	// The agent is gone: withdraw its open questions before exiting.
	stop()
	s.calls.Wait()
	return lines.Err()
}

func (s *server) handle(ctx context.Context, m rpc) {
	if m.Method == "notifications/cancelled" {
		var p struct {
			ID json.RawMessage `json:"requestId"`
		}
		json.Unmarshal(m.Params, &p)
		s.lock.Lock()
		if cancel := s.open[string(p.ID)]; cancel != nil {
			cancel()
		}
		s.lock.Unlock()
		return
	}
	if len(m.ID) == 0 || m.Method == "" {
		return
	}
	switch m.Method {
	case "initialize":
		var p struct {
			Version string `json:"protocolVersion"`
			Client  struct {
				Name string `json:"name"`
			} `json:"clientInfo"`
		}
		json.Unmarshal(m.Params, &p)
		if p.Version == "" {
			p.Version = "2025-06-18"
		}
		s.client = p.Client.Name
		s.send(object{"id": m.ID, "result": object{"protocolVersion": p.Version, "capabilities": object{"tools": object{}},
			"serverInfo": object{"name": "human-copilot", "version": version}}})
	case "ping":
		s.send(object{"id": m.ID, "result": object{}})
	case "tools/list":
		s.send(object{"id": m.ID, "result": object{"tools": []object{{"name": toolName, "description": toolDescription, "inputSchema": toolSchema}}}})
	case "tools/call":
		ctx, cancel := context.WithCancel(ctx)
		key, from := string(m.ID), s.from()
		s.lock.Lock()
		if s.open[key] != nil {
			s.lock.Unlock()
			cancel()
			s.fail(m.ID, -32600, "This request ID is already in use")
			return
		}
		s.open[key] = cancel
		s.lock.Unlock()
		s.calls.Go(func() {
			defer func() {
				cancel()
				s.lock.Lock()
				delete(s.open, key)
				s.lock.Unlock()
			}()
			s.call(ctx, m, from)
		})
	default:
		s.fail(m.ID, -32601, "Method not found")
	}
}

func (s *server) from() string {
	if s.label != "" {
		return s.label
	}
	label := s.client
	if label == "" {
		label = "agent"
	}
	if dir, err := os.Getwd(); err == nil {
		label += " · " + filepath.Base(dir)
	}
	return label
}

func (s *server) call(ctx context.Context, m rpc, from string) {
	var p struct {
		Name string `json:"name"`
		Meta struct {
			Token json.RawMessage `json:"progressToken"`
		} `json:"_meta"`
		Arguments struct {
			Summary string   `json:"summary"`
			Mode    string   `json:"mode"`
			Options []Option `json:"options"`
			Timeout float64  `json:"timeout"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal(m.Params, &p); err != nil {
		s.fail(m.ID, -32602, "Invalid arguments: "+err.Error())
		return
	}
	if p.Name != toolName {
		s.fail(m.ID, -32602, "Unknown tool")
		return
	}
	if len(p.Meta.Token) > 0 {
		done := make(chan struct{})
		defer close(done)
		go s.progress(p.Meta.Token, done)
	}
	timeout := defaultTimeout
	if p.Arguments.Timeout > 0 {
		timeout = time.Duration(min(max(p.Arguments.Timeout, 30), maxTimeout.Seconds())) * time.Second
	}
	r, err := newRequest(p.Arguments.Summary, p.Arguments.Mode, from, p.Arguments.Options, timeout)
	result := object{"isError": true}
	if err != nil {
		result["content"] = text("The request was not sent: " + err.Error())
	} else {
		o := ask(ctx, s.transport, r, timeout)
		result = object{"content": text(o.Text), "structuredContent": o, "isError": o.Status == "error"}
	}
	s.send(object{"id": m.ID, "result": result})
}

func text(s string) []object { return []object{{"type": "text", "text": s}} }

// progress keeps clients that reset their tool deadline on activity from giving up early.
func (s *server) progress(token json.RawMessage, done chan struct{}) {
	tick := time.NewTicker(progressEvery)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case <-done:
			return
		case <-tick.C:
			s.send(object{"method": "notifications/progress", "params": object{"progressToken": token, "progress": n, "message": "Waiting for the operator"}})
		}
	}
}

// Outcome is the result of one request. Status is answered, declined, timeout, cancelled or error.
type Outcome struct {
	Status string   `json:"status"`
	ID     string   `json:"id"`
	Choice string   `json:"choice,omitempty"`
	Steps  []string `json:"steps,omitempty"`
	Reply  string   `json:"reply,omitempty"`
	Files  []string `json:"files,omitempty"`
	Text   string   `json:"text"`
}

func ask(ctx context.Context, t Transport, r Request, timeout time.Duration) Outcome {
	ctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	a, err := t.Ask(ctx, r)
	o := Outcome{Status: "error", ID: r.ID}
	switch {
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil:
		o.Status, o.Text = "timeout", fmt.Sprintf("NO ANSWER within %s. This is not approval. Record the step as unverified and continue other work.", timeout)
	case errors.Is(err, context.Canceled):
		o.Status, o.Text = "cancelled", "The request was withdrawn before an answer."
	case err != nil:
		o.Text = "No answer was received: " + err.Error() + ". This is not approval."
	default:
		o = Outcome{a.Status, r.ID, a.Choice, a.Steps, a.Text, a.Files, a.render(r)}
	}
	return o
}
