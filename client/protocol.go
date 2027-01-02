// Wire format shared by every transport: one request, one answer, both JSON.
// docs/transports.md describes the contract for other implementations.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	protocolVersion = 1
	maxMessage      = 1 << 20
	maxSummary      = 6000
	maxOptions      = 12
	maxSteps        = 20
)

var (
	idPattern   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	stepPattern = regexp.MustCompile(`^\s{0,3}\d{1,2}[.)]\s+(\S.*)$`)
)

type Option struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Hint  string `json:"hint,omitempty"`
}

type Request struct {
	Version int      `json:"human_copilot"`
	ID      string   `json:"id"`
	From    string   `json:"from,omitempty"`
	Mode    string   `json:"mode"`
	Summary string   `json:"summary"`
	Steps   []string `json:"steps,omitempty"`
	Options []Option `json:"options,omitempty"`
	Expires string   `json:"expires,omitempty"`
}

// Answer.Status is "answered" or "declined". Files are paths readable by the agent.
type Answer struct {
	Version int      `json:"human_copilot"`
	ID      string   `json:"id"`
	Status  string   `json:"status"`
	Choice  string   `json:"choice,omitempty"`
	Steps   []string `json:"steps,omitempty"`
	Text    string   `json:"text,omitempty"`
	Files   []string `json:"files,omitempty"`
}

func newRequest(summary, mode, from string, options []Option, timeout time.Duration) (Request, error) {
	raw := make([]byte, 16)
	rand.Read(raw)
	r := Request{Version: protocolVersion, ID: hex.EncodeToString(raw), From: printable(from, 120), Mode: mode,
		Summary: strings.TrimSpace(summary), Options: options,
		Expires: time.Now().Add(timeout).UTC().Format(time.RFC3339)}
	intro, steps := splitSteps(r.Summary)
	if r.Mode == "" {
		switch {
		case len(options) > 0:
			r.Mode = "choice"
		case len(steps) > 0:
			r.Mode = "checklist"
		default:
			r.Mode = "text"
		}
	}
	if r.Mode == "checklist" {
		r.Summary, r.Steps = intro, steps
	}
	return r, r.validate()
}

// splitSteps separates numbered steps from the text before them. Later lines belong to their step.
func splitSteps(summary string) (string, []string) {
	var intro, steps []string
	for _, line := range strings.Split(summary, "\n") {
		if m := stepPattern.FindStringSubmatch(line); m != nil {
			steps = append(steps, strings.TrimSpace(m[1]))
		} else if len(steps) == 0 {
			intro = append(intro, line)
		} else if extra := strings.TrimSpace(line); extra != "" {
			steps[len(steps)-1] += "\n" + extra
		}
	}
	return strings.TrimSpace(strings.Join(intro, "\n")), steps
}

func (r Request) validate() error {
	size := len(r.Summary)
	for _, step := range r.Steps {
		if strings.TrimSpace(step) == "" {
			return errors.New("a step is empty")
		}
		size += len(step)
	}
	switch {
	case r.Version != protocolVersion:
		return fmt.Errorf("unsupported human_copilot version %d", r.Version)
	case !idPattern.MatchString(r.ID):
		return errors.New("invalid request id")
	case strings.TrimSpace(r.Summary) == "" && len(r.Steps) == 0:
		return errors.New("summary is empty")
	case size > maxSummary:
		return fmt.Errorf("the request is %d bytes; shorten it to %d", size, maxSummary)
	case r.Mode != "checklist" && len(r.Steps) > 0:
		return errors.New("steps belong to mode checklist")
	case r.Mode != "choice" && len(r.Options) > 0:
		return errors.New("options belong to mode choice")
	}
	switch r.Mode {
	case "text", "ack":
	case "checklist":
		if len(r.Steps) == 0 || len(r.Steps) > maxSteps {
			return fmt.Errorf("a checklist needs 1-%d numbered steps, one per line (\"1. ...\")", maxSteps)
		}
	case "choice":
		if len(r.Options) < 2 || len(r.Options) > maxOptions {
			return fmt.Errorf("a choice needs 2-%d options", maxOptions)
		}
		seen := map[string]bool{}
		for _, o := range r.Options {
			if strings.TrimSpace(o.Value) == "" || strings.TrimSpace(o.Label) == "" || seen[o.Value] {
				return errors.New("each option needs a unique value and a label")
			}
			seen[o.Value] = true
		}
	default:
		return errors.New("mode must be checklist, text, choice or ack")
	}
	return r.expiry()
}

func (r Request) expiry() error {
	if r.Expires == "" {
		return nil
	}
	if _, err := time.Parse(time.RFC3339, r.Expires); err != nil {
		return errors.New("expires must be an RFC 3339 time")
	}
	return nil
}

// validate never lets a malformed or mismatched reply read as a human decision.
func (a Answer) validate(r Request) error {
	if a.Version != protocolVersion || a.ID != r.ID {
		return errors.New("the answer belongs to another request")
	}
	if a.Status == "declined" {
		if a.Choice != "" || len(a.Steps) > 0 {
			return errors.New("a declined request cannot carry a choice or step results")
		}
		return nil
	}
	if a.Status != "answered" {
		return fmt.Errorf("unknown answer status %q", a.Status)
	}
	if r.Mode != "choice" && a.Choice != "" || r.Mode != "checklist" && len(a.Steps) > 0 {
		return errors.New("the answer does not fit the request mode")
	}
	switch r.Mode {
	case "choice":
		for _, o := range r.Options {
			if o.Value == a.Choice {
				return nil
			}
		}
		if a.Choice != "" {
			return errors.New("the answer names an option that was not offered")
		}
		if strings.TrimSpace(a.Text) == "" {
			return errors.New("the answer has neither a choice nor text")
		}
	case "checklist":
		if len(a.Steps) != len(r.Steps) && !(len(a.Steps) == 0 && strings.TrimSpace(a.Text) != "") {
			return errors.New("the answer does not cover every step")
		}
		for _, v := range a.Steps {
			if v != "done" && v != "failed" && v != "not-done" {
				return fmt.Errorf("unknown step result %q", v)
			}
		}
	case "text":
		if strings.TrimSpace(a.Text) == "" && len(a.Files) == 0 {
			return errors.New("the answer is empty")
		}
	}
	return nil
}

// render is what the agent reads. Unclear outcomes are spelled out so none reads as approval.
func (a Answer) render(r Request) string {
	var b strings.Builder
	if a.Status == "declined" {
		b.WriteString("DECLINED. The operator did not do or approve this. Do not repeat the request; continue other work.")
	}
	if a.Choice != "" {
		for _, o := range r.Options {
			if o.Value == a.Choice {
				fmt.Fprintf(&b, "CHOICE: %s (%s)", o.Value, o.Label)
			}
		}
	}
	for i, v := range a.Steps {
		fmt.Fprintf(&b, "%d. %s: %s\n", i+1, strings.ToUpper(strings.ReplaceAll(v, "-", " ")), r.Steps[i])
	}
	if a.Status == "answered" && r.Mode == "ack" {
		b.WriteString("ACKNOWLEDGED.")
	}
	if a.Status == "answered" && len(a.Steps) == 0 && r.Mode == "checklist" {
		b.WriteString("The operator replied without step results. Treat the steps as unverified.")
	}
	if a.Text != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("Operator: " + a.Text)
	}
	for _, f := range a.Files {
		b.WriteString("\nFile: " + f)
	}
	return strings.TrimSpace(b.String())
}

func encode(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func decode(r io.Reader, v any) error {
	raw, err := io.ReadAll(io.LimitReader(r, maxMessage+1))
	if err != nil {
		return err
	}
	if len(raw) > maxMessage {
		return errors.New("message exceeds 1 MiB")
	}
	if !utf8.Valid(raw) {
		return errors.New("message is not UTF-8")
	}
	return json.Unmarshal(raw, v)
}

// printable drops control and format characters before text reaches a terminal or a label.
func printable(s string, limit int) string {
	out := strings.Map(func(c rune) rune {
		if c == '\n' || c == '\t' || !unicode.Is(unicode.Cc, c) && !unicode.Is(unicode.Cf, c) &&
			!unicode.Is(unicode.Zl, c) && !unicode.Is(unicode.Zp, c) {
			return c
		}
		return '�'
	}, s)
	if r := []rune(out); len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return out
}
