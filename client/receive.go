// Reference upstream end: accept requests on a socket, HTTP or a spool, then
// answer at this terminal or relay them over another transport.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxPending = 64
	longPoll   = 50 * time.Second
	keepAnswer = 10 * time.Minute
)

type handler func(context.Context, Request) (Answer, error)

// bounded honours the sender's expiry so an old question never reaches the operator.
func bounded(h handler) handler {
	return func(ctx context.Context, r Request) (Answer, error) {
		if r.Expires != "" {
			until, _ := time.Parse(time.RFC3339, r.Expires)
			var stop context.CancelFunc
			ctx, stop = context.WithDeadline(ctx, until)
			defer stop()
			if ctx.Err() != nil {
				return Answer{}, ctx.Err()
			}
		}
		a, err := h(ctx, r)
		if err == nil {
			err = a.validate(r)
		}
		return a, err
	}
}

func receive(ctx context.Context, address, tokenFile string, h handler) error {
	h = bounded(h)
	kind, rest, _ := strings.Cut(address, ":")
	switch kind {
	case "unix", "tcp":
		s, err := parseSocket(address)
		if err != nil {
			return err
		}
		return receiveSocket(ctx, s, h)
	case "http":
		if tokenFile == "" {
			return errors.New("an http listener needs --token-file")
		}
		token, err := readToken(tokenFile)
		if err != nil {
			return err
		}
		listener, err := net.Listen("tcp", rest)
		if err != nil {
			return err
		}
		srv := &http.Server{Handler: newUpstream(ctx, token, h), ReadHeaderTimeout: 10 * time.Second}
		defer context.AfterFunc(ctx, func() { srv.Close() })()
		if err = srv.Serve(listener); ctx.Err() != nil {
			err = nil
		}
		return err
	case "spool":
		if !filepath.IsAbs(expand(rest)) {
			return errors.New("spool needs an absolute path")
		}
		return receiveSpool(ctx, spool{expand(rest)}, h)
	}
	return errors.New("--listen takes unix:PATH, tcp:HOST:PORT, http:HOST:PORT or spool:DIR")
}

func receiveSocket(ctx context.Context, s socket, h handler) error {
	if s.network == "unix" {
		if info, err := os.Lstat(s.address); err == nil && info.Mode()&os.ModeSocket != 0 {
			if conn, err := net.Dial("unix", s.address); err == nil {
				conn.Close()
				return errors.New("another receiver is using " + s.address)
			}
			os.Remove(s.address)
		}
	}
	listener, err := net.Listen(s.network, s.address)
	if err != nil {
		return err
	}
	defer listener.Close()
	defer context.AfterFunc(ctx, func() { listener.Close() })()
	if s.network == "unix" {
		if err := os.Chmod(s.address, 0o600); err != nil {
			return err
		}
	}
	slots := make(chan struct{}, maxPending)
	for {
		conn, err := listener.Accept()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		slots <- struct{}{}
		go func() {
			defer func() { conn.Close(); <-slots }()
			conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			line, err := readLine(conn)
			var r Request
			if err != nil || decode(bytes.NewReader(line), &r) != nil || r.validate() != nil {
				return
			}
			conn.SetReadDeadline(time.Time{})
			ctx, stop := context.WithCancel(ctx)
			defer stop()
			go func() { io.Copy(io.Discard, conn); stop() }()
			if a, err := h(ctx, r); err == nil {
				conn.Write(encode(a))
			}
		}()
	}
}

func receiveSpool(ctx context.Context, s spool, h handler) error {
	if err := os.MkdirAll(filepath.Join(s.dir, "requests"), 0o700); err != nil {
		return err
	}
	open := map[string]context.CancelFunc{}
	tick := time.NewTicker(spoolPoll)
	defer tick.Stop()
	for {
		names, err := os.ReadDir(filepath.Join(s.dir, "requests"))
		if err != nil {
			return err
		}
		present := map[string]bool{}
		for _, entry := range names {
			id, ok := strings.CutSuffix(entry.Name(), ".json")
			if !ok || !idPattern.MatchString(id) {
				continue
			}
			present[id] = true
			if open[id] != nil || len(open) >= maxPending {
				continue
			}
			var r Request
			if s.read("requests", id, &r) != nil || r.ID != id || r.validate() != nil {
				continue
			}
			call, cancel := context.WithCancel(ctx)
			open[id] = cancel
			go func() {
				if a, err := h(call, r); err == nil {
					if err := s.write("answers", id, a); err != nil {
						fmt.Fprintln(os.Stderr, "human-copilot:", err)
					}
				}
			}()
		}
		for id, cancel := range open {
			if !present[id] {
				cancel()
				delete(open, id)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

type pending struct {
	done   chan struct{}
	cancel context.CancelFunc
	answer Answer
	err    error
}

type upstream struct {
	ctx   context.Context
	token string
	h     handler
	lock  sync.Mutex
	open  map[string]*pending
}

func newUpstream(ctx context.Context, token string, h handler) *upstream {
	return &upstream{ctx: ctx, token: token, h: h, open: map[string]*pending{}}
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	given := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(given), []byte(u.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if req.Method == http.MethodPost {
		u.submit(w, req)
		return
	}
	id := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
	u.lock.Lock()
	p := u.open[id]
	if req.Method == http.MethodDelete {
		delete(u.open, id)
	}
	u.lock.Unlock()
	switch {
	case p == nil:
		http.Error(w, "unknown request", http.StatusNotFound)
	case req.Method == http.MethodDelete:
		p.cancel()
		w.WriteHeader(http.StatusNoContent)
	case req.Method != http.MethodGet:
		w.WriteHeader(http.StatusMethodNotAllowed)
	default:
		select {
		case <-p.done:
			if p.err != nil {
				http.Error(w, "the request ended without an answer", http.StatusGone)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write(encode(p.answer))
		case <-time.After(longPoll):
			w.WriteHeader(http.StatusAccepted)
		case <-req.Context().Done():
		}
	}
}

func (u *upstream) submit(w http.ResponseWriter, req *http.Request) {
	var r Request
	err := decode(req.Body, &r)
	if err == nil {
		err = r.validate()
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	u.lock.Lock()
	defer u.lock.Unlock()
	if u.open[r.ID] == nil {
		if len(u.open) >= maxPending {
			http.Error(w, "too many open requests", http.StatusTooManyRequests)
			return
		}
		ctx, cancel := context.WithCancel(u.ctx)
		p := &pending{done: make(chan struct{}), cancel: cancel}
		u.open[r.ID] = p
		go func() {
			defer cancel()
			p.answer, p.err = u.h(ctx, r)
			close(p.done)
			time.AfterFunc(keepAnswer, func() {
				u.lock.Lock()
				defer u.lock.Unlock()
				if u.open[r.ID] == p {
					delete(u.open, r.ID)
				}
			})
		}()
	}
	w.WriteHeader(http.StatusAccepted)
}

// terminal asks one question at a time on the operator's own terminal.
type terminal struct {
	turn  chan struct{}
	lines chan string
	out   io.Writer
}

func newTerminal(in io.Reader, out io.Writer) *terminal {
	t := &terminal{make(chan struct{}, 1), make(chan string), out}
	go func() {
		defer close(t.lines)
		for s := bufio.NewScanner(in); s.Scan(); {
			t.lines <- s.Text()
		}
	}()
	return t
}

func (t *terminal) prompt(ctx context.Context, label string) (string, error) {
	fmt.Fprint(t.out, label)
	select {
	case <-ctx.Done():
		fmt.Fprintln(t.out, "\n(withdrawn)")
		return "", ctx.Err()
	case line, ok := <-t.lines:
		if !ok {
			return "", io.EOF
		}
		return strings.TrimSpace(line), nil
	}
}

func (t *terminal) answer(ctx context.Context, r Request) (Answer, error) {
	select {
	case t.turn <- struct{}{}:
		defer func() { <-t.turn }()
	case <-ctx.Done():
		return Answer{}, ctx.Err()
	}
	a := Answer{Version: protocolVersion, ID: r.ID, Status: "answered"}
	fmt.Fprintf(t.out, "\a\n── %s · %s ──\n%s\n", printable(r.From, 120), r.Mode, printable(r.Summary, maxSummary))
	for i, o := range r.Options {
		fmt.Fprintf(t.out, "  %d. %s  %s\n", i+1, printable(o.Label, 300), printable(o.Hint, 300))
	}
	for i, step := range r.Steps {
		for {
			v, err := t.prompt(ctx, fmt.Sprintf("%d. %s\n   [d]one, [f]ailed, [n]ot done, [x] decline all: ", i+1, printable(step, maxSummary)))
			if err != nil {
				return Answer{}, err
			}
			if v == "x" {
				return t.decline(ctx, r)
			}
			if result := map[string]string{"d": "done", "f": "failed", "n": "not-done"}[v]; result != "" {
				a.Steps = append(a.Steps, result)
				break
			}
		}
	}
	for r.Mode == "choice" && a.Choice == "" {
		v, err := t.prompt(ctx, "Option number, or x to decline: ")
		if err != nil {
			return Answer{}, err
		}
		if v == "x" {
			return t.decline(ctx, r)
		}
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= len(r.Options) {
			a.Choice = r.Options[n-1].Value
		}
	}
	label := map[string]string{"text": "Reply, or x to decline: ", "ack": "Enter to acknowledge, or x to decline: "}[r.Mode]
	if label == "" {
		label = "Note (optional): "
	}
	for {
		v, err := t.prompt(ctx, label)
		if err != nil {
			return Answer{}, err
		}
		if v == "x" && (r.Mode == "text" || r.Mode == "ack") {
			return t.decline(ctx, r)
		}
		a.Text = v
		if r.Mode != "text" || v != "" {
			return a, nil
		}
	}
}

func (t *terminal) decline(ctx context.Context, r Request) (Answer, error) {
	note, err := t.prompt(ctx, "Reason (optional): ")
	return Answer{Version: protocolVersion, ID: r.ID, Status: "declined", Text: note}, err
}
