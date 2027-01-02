// Desktop calls: the request is one operator-reviewed call and the decision carries the answer.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	defaultCalls = "~/.local/bin/desktop-call"
	maxCall      = 8192
	// Calls refuses answers after the deadline. One accepted just before it still needs delivery.
	deliveryGrace = 5 * time.Second
	// Automatic notice from the receiving desktop's helper. It is not an answer.
	waitingNotice = "Received. Waiting for project review. This is an automatic status update."
)

var callID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}-[0-9a-f]{32}$`)

type CallsConfig struct {
	Target  string `json:"target,omitempty"`
	Command string `json:"command,omitempty"`
}

type calls struct{ target, command string }

type callRecord struct {
	Status   string `json:"status"`
	Message  string `json:"message"`
	Operator string `json:"operator"`
	Folder   string `json:"folder"`
	Files    []struct {
		Path string `json:"path"`
	} `json:"files"`
}

func newCalls(c CallsConfig) (Transport, error) {
	t := calls{target: c.Target, command: expand(c.Command)}
	if t.target == "" {
		t.target = "ubuntu"
	}
	if c.Command == "" {
		t.command = expand(defaultCalls)
	}
	if strings.HasPrefix(t.target, "-") {
		return nil, errors.New("calls.target must be a desktop ID")
	}
	return t, nil
}

func (t calls) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, t.command, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	return out, commandError(ctx, "desktop-call "+args[0], err)
}

func (t calls) Check(ctx context.Context) (string, error) {
	out, err := t.run(ctx, nil, "targets")
	if err != nil {
		return "", err
	}
	for _, name := range strings.Fields(string(out)) {
		if name == t.target {
			return "calls to " + t.target, nil
		}
	}
	return "", fmt.Errorf("desktop-call has no target %q", t.target)
}

func (t calls) Ask(ctx context.Context, r Request) (Answer, error) {
	message := encode(r)
	if len(message) > maxCall {
		return Answer{}, fmt.Errorf("the request is %d bytes as a call; shorten it to fit %d", len(message), maxCall)
	}
	out, err := t.run(ctx, message, "send", t.target, "-m", "-")
	if err != nil {
		return Answer{}, err
	}
	key := strings.TrimSpace(string(out))
	if !callID.MatchString(key) {
		return Answer{}, errors.New("desktop-call send returned no call ID")
	}
	late, stop := overtime(ctx, deliveryGrace)
	defer stop()
	record, err := t.record(late, "wait", key)
	if err != nil {
		// Take an unreviewed question back so the operator never answers a dead request.
		release, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		t.run(release, nil, "withdraw", key)
		return Answer{}, err
	}
	switch record.Status {
	case "answered":
		var a Answer
		if err := json.Unmarshal([]byte(record.Operator), &a); err != nil {
			return Answer{}, errors.New("the operator's answer could not be read")
		}
		a.Files = record.paths()
		return a, a.validate(r)
	case "rejected":
		return Answer{Version: protocolVersion, ID: r.ID, Status: "declined", Text: record.Operator, Files: record.paths()}, nil
	case "approved":
		return t.reply(ctx, key, r)
	}
	return Answer{}, fmt.Errorf("unexpected call status %q", record.Status)
}

// overtime outlives ctx's deadline by grace but still ends when the agent cancels.
func overtime(ctx context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	late, stop := context.WithCancel(context.WithoutCancel(ctx))
	if until, ok := ctx.Deadline(); ok {
		late, stop = context.WithDeadline(late, until.Add(grace))
	}
	context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.Canceled) {
			stop()
		}
	})
	return late, stop
}

func (t calls) record(ctx context.Context, args ...string) (callRecord, error) {
	var record callRecord
	out, err := t.run(ctx, nil, args...)
	if err == nil {
		err = json.Unmarshal(out, &record)
	}
	return record, err
}

// reply covers a request that was delivered like an ordinary call, for example to another desktop.
func (t calls) reply(ctx context.Context, key string, r Request) (Answer, error) {
	cmd := exec.CommandContext(ctx, t.command, "watch", "--reply-to", key)
	cmd.WaitDelay = 5 * time.Second
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return Answer{}, err
	}
	if err := cmd.Start(); err != nil {
		return Answer{}, err
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	lines := json.NewDecoder(pipe)
	for {
		var record callRecord
		if err := lines.Decode(&record); err != nil {
			if ctx.Err() != nil {
				return Answer{}, ctx.Err()
			}
			return Answer{}, errors.New("desktop-call stopped watching for the reply")
		}
		if record.Status != "received" || record.Message == waitingNotice {
			continue
		}
		return record.answer(r)
	}
}

func (c callRecord) answer(r Request) (Answer, error) {
	var a Answer
	if json.Unmarshal([]byte(c.Message), &a) != nil || a.Version == 0 {
		a = Answer{Version: protocolVersion, ID: r.ID, Status: "answered", Text: c.Message}
		if r.Mode == "choice" {
			for _, o := range r.Options {
				if strings.TrimSpace(c.Message) == o.Value {
					a.Choice, a.Text = o.Value, ""
				}
			}
		}
	}
	a.Files = c.paths()
	return a, a.validate(r)
}

func (c callRecord) paths() []string {
	var paths []string
	for _, f := range c.Files {
		if c.Folder != "" && filepath.IsLocal(f.Path) {
			paths = append(paths, filepath.Join(c.Folder, f.Path))
		}
	}
	return paths
}
