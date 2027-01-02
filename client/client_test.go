// Every transport against a real peer: answers, declines, withdrawal and malformed replies.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var choices = []Option{{Value: "stay", Label: "Stay"}, {Value: "move", Label: "Move", Hint: "10 min down"}}

func request(t *testing.T, summary, mode string, options []Option) Request {
	t.Helper()
	r, err := newRequest(summary, mode, "test", options, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func pick(_ context.Context, r Request) (Answer, error) {
	return Answer{Version: 1, ID: r.ID, Status: "answered", Choice: "move", Text: "go"}, nil
}

func TestRequestModes(t *testing.T) {
	r := request(t, "Plug in the board.\n1. Open the lid\n   slowly\n2) Press reset", "", nil)
	if r.Mode != "checklist" || len(r.Steps) != 2 || r.Steps[0] != "Open the lid\nslowly" || r.Summary != "Plug in the board." {
		t.Fatalf("%+v", r)
	}
	if r = request(t, "Which?", "", choices); r.Mode != "choice" {
		t.Fatal(r.Mode)
	}
	if r = request(t, "1. keep as prose", "text", nil); len(r.Steps) != 0 {
		t.Fatal(r.Steps)
	}
	for _, bad := range []struct {
		summary, mode string
		options       []Option
	}{{"", "", nil}, {"x", "checklist", nil}, {"x", "choice", nil}, {"x", "ack", choices}, {"x", "nope", nil},
		{"x", "choice", choices[:1]}, {"x", "", []Option{choices[0], choices[0]}}, {strings.Repeat("x", 6001), "", nil}} {
		if _, err := newRequest(bad.summary, bad.mode, "", bad.options, time.Minute); err == nil {
			t.Errorf("accepted %.20q %s", bad.summary, bad.mode)
		}
	}
}

func TestAnswersMustFitTheRequest(t *testing.T) {
	choice, steps, ack := request(t, "Which?", "", choices), request(t, "1. a\n2. b", "", nil), request(t, "ok?", "ack", nil)
	for _, c := range []struct {
		r  Request
		a  Answer
		ok bool
	}{
		{choice, Answer{Status: "answered", Choice: "move"}, true},
		{choice, Answer{Status: "answered", Choice: "delete"}, false},
		{choice, Answer{Status: "answered"}, false},
		{choice, Answer{Status: "answered", Text: "neither"}, true},
		{choice, Answer{Status: "declined", Choice: "move"}, false},
		{choice, Answer{Status: "approved"}, false},
		{steps, Answer{Status: "answered", Steps: []string{"done", "not-done"}}, true},
		{steps, Answer{Status: "answered", Steps: []string{"done"}}, false},
		{steps, Answer{Status: "answered", Steps: []string{"done", "passed"}}, false},
		{ack, Answer{Status: "answered"}, true},
		{ack, Answer{Status: "answered", Choice: "move"}, false},
	} {
		c.a.Version, c.a.ID = 1, c.r.ID
		if err := c.a.validate(c.r); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.a, err)
		}
	}
	if (Answer{Version: 1, ID: strings.Repeat("0", 32), Status: "answered"}).validate(ack) == nil {
		t.Error("accepted another request's answer")
	}
	if out := (Answer{Status: "answered", Steps: []string{"done", "not-done"}}).render(steps); out != "1. DONE: a\n2. NOT DONE: b" {
		t.Error(out)
	}
}

// withdrawn checks that cancelling the asker cancels the operator's side too.
func withdrawn(t *testing.T, transport Transport, entered, ended chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-entered; cancel() }()
	if o := ask(ctx, transport, request(t, "Which?", "", choices), time.Minute); o.Status != "cancelled" {
		t.Fatalf("%+v", o)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the request stayed with the operator")
	}
}

func block(entered, ended chan struct{}) handler {
	return func(ctx context.Context, _ Request) (Answer, error) {
		close(entered)
		<-ctx.Done()
		close(ended)
		return Answer{}, ctx.Err()
	}
}

func eventually(t *testing.T, transport Transport) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := transport.Check(context.Background()); err == nil {
			return
		} else if time.Now().After(end) {
			t.Fatal(err)
		}
	}
}

func TestReceiversRoundTripAndWithdraw(t *testing.T) {
	for _, kind := range []string{"unix", "tcp", "http", "spool"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			start := func(h handler) Transport {
				dir := t.TempDir()
				ctx, stop := context.WithCancel(context.Background())
				var address string
				var c Config
				token := filepath.Join(dir, "token")
				os.WriteFile(token, []byte("0123456789abcdef\n"), 0o600)
				switch kind {
				case "unix":
					address = "unix:" + filepath.Join(dir, "s")
					c = Config{Transport: "socket", Socket: SocketConfig{address}}
				case "spool":
					address = "spool:" + dir
					c = Config{Transport: "spool", Spool: SpoolConfig{dir}}
				default:
					l, err := net.Listen("tcp", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					l.Close()
					address = kind + ":" + l.Addr().String()
					c = Config{Transport: "socket", Socket: SocketConfig{address}}
					if kind == "http" {
						c = Config{Transport: "http", HTTP: HTTPConfig{URL: "http://" + l.Addr().String() + "/v1", TokenFile: token}}
					}
				}
				done := make(chan error, 1)
				go func() { done <- receive(ctx, address, token, h) }()
				t.Cleanup(func() {
					stop()
					if err := <-done; err != nil {
						t.Error(err)
					}
				})
				transport, err := c.open()
				if err != nil {
					t.Fatal(err)
				}
				eventually(t, transport)
				return transport
			}
			o := ask(context.Background(), start(pick), request(t, "Which?", "", choices), time.Minute)
			if o.Status != "answered" || o.Choice != "move" || o.Reply != "go" {
				t.Fatalf("%+v", o)
			}
			entered, ended := make(chan struct{}), make(chan struct{})
			withdrawn(t, start(block(entered, ended)), entered, ended)
		})
	}
}

func TestHTTPRetriesProxyAndRefusals(t *testing.T) {
	r := request(t, "Which?", "", choices)
	var lock sync.Mutex
	var seen []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		seen = append(seen, q.Method)
		switch len(seen) {
		case 1, 3:
			w.WriteHeader(http.StatusBadGateway)
		case 2:
			w.WriteHeader(http.StatusAccepted)
		default:
			a, _ := pick(nil, r)
			w.Write(encode(a))
		}
	}))
	defer origin.Close()
	proxied := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		proxied++
		if q.URL.Host != "upstream.invalid" {
			t.Error(q.URL)
		}
		q2, _ := http.NewRequest(q.Method, origin.URL, q.Body)
		res, err := http.DefaultTransport.RoundTrip(q2)
		if err != nil {
			t.Error(err)
			return
		}
		defer res.Body.Close()
		w.WriteHeader(res.StatusCode)
		io.Copy(w, res.Body)
	}))
	defer proxy.Close()
	transport, err := newHTTP(HTTPConfig{URL: "http://upstream.invalid/ask", Proxy: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	transport.(*httpTransport).retry = time.Millisecond
	if o := ask(context.Background(), transport, r, time.Minute); o.Choice != "move" || proxied != 4 || strings.Join(seen, " ") != "POST POST GET GET" {
		t.Fatalf("%+v %d %v", o, proxied, seen)
	}
	token := filepath.Join(t.TempDir(), "token")
	os.WriteFile(token, []byte("0123456789abcdef"), 0o600)
	for _, bad := range []HTTPConfig{{URL: "ftp://x"}, {URL: "https://user:pw@x/"}, {URL: "https://x/", Proxy: "ftp://y"},
		{URL: "http://pilot.example.com/", TokenFile: token}, {URL: "http://pilot.example.com/", Headers: map[string]string{"X-Key": "v"}}} {
		if _, err := newHTTP(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	// Redirects are refused so a request never follows one to another host.
	moved := httptest.NewServer(http.RedirectHandler(origin.URL, http.StatusTemporaryRedirect))
	defer moved.Close()
	transport, _ = newHTTP(HTTPConfig{URL: moved.URL})
	if o := ask(context.Background(), transport, r, time.Minute); o.Status != "error" {
		t.Fatalf("%+v", o)
	}
}

func TestSOCKSProxy(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		var r Request
		decode(q.Body, &r)
		a, _ := pick(nil, r)
		w.Write(encode(a))
	}))
	defer origin.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		head := make([]byte, 2)
		io.ReadFull(conn, head)
		io.ReadFull(conn, make([]byte, head[1]))
		conn.Write([]byte{5, 0})
		ask := make([]byte, 5)
		io.ReadFull(conn, ask)
		io.ReadFull(conn, make([]byte, int(ask[4])+2))
		conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
		up, err := net.Dial("tcp", origin.Listener.Addr().String())
		if err != nil {
			return
		}
		defer up.Close()
		go io.Copy(up, conn)
		io.Copy(conn, up)
	}()
	transport, err := newHTTP(HTTPConfig{URL: "http://upstream.invalid/", Proxy: "socks5h://" + l.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	if o := ask(context.Background(), transport, request(t, "Which?", "", choices), time.Minute); o.Choice != "move" {
		t.Fatalf("%+v", o)
	}
}

func script(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "program")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCommand(t *testing.T) {
	reply := script(t, `id=$(sed 's/.*"id":"\([0-9a-f]*\)".*/\1/'); printf '{"human_copilot":1,"id":"%s","status":"%s"}' "$id" "$1"`)
	r := request(t, "ok?", "ack", nil)
	for arg, want := range map[string]string{"answered": "answered", "declined": "declined", "approved": "error"} {
		transport, _ := newCommand(CommandConfig{[]string{reply, arg}})
		if o := ask(context.Background(), transport, r, time.Minute); o.Status != want {
			t.Errorf("%s: %+v", arg, o)
		}
	}
	transport, _ := newCommand(CommandConfig{[]string{script(t, "echo no route >&2; exit 3")}})
	if o := ask(context.Background(), transport, r, time.Minute); o.Status != "error" || !strings.Contains(o.Text, "no route") {
		t.Errorf("%+v", o)
	}
	transport, _ = newCommand(CommandConfig{[]string{script(t, "exec sleep 30")}})
	if o := ask(context.Background(), transport, r, 50*time.Millisecond); o.Status != "timeout" || !strings.Contains(o.Text, "not approval") {
		t.Errorf("%+v", o)
	}
}

func TestCalls(t *testing.T) {
	key := "desk-" + strings.Repeat("a", 32)
	// The stand-in keeps each request and replies with the decision named by $DECISION.
	fake := script(t, `cd "$(dirname "$0")"; echo "$@" >> log
case "$1" in
targets) echo ubuntu other ;;
send) cat > request; echo `+key+` ;;
wait) id=$(sed 's/.*"id":"\([0-9a-f]*\)".*/\1/' request); . ./decision ;;
watch) echo '{"status":"received","message":"`+waitingNotice+`"}'; echo '{"status":"received","message":"move"}' ;;
withdraw) ;;
esac`)
	dir := filepath.Dir(fake)
	transport, _ := newCalls(CallsConfig{Command: fake})
	if route, err := transport.Check(context.Background()); err != nil || route != "calls to ubuntu" {
		t.Fatal(route, err)
	}
	r := request(t, "Which? <a> & é", "", choices)
	try := func(decision string, timeout time.Duration) Outcome {
		os.WriteFile(filepath.Join(dir, "decision"), []byte(decision), 0o600)
		return ask(context.Background(), transport, r, timeout)
	}
	o := try(`printf '{"status":"answered","folder":"/in","files":[{"path":"operator/a.txt"},{"path":"../x"}],"operator":"{\\"human_copilot\\":1,\\"id\\":\\"%s\\",\\"status\\":\\"answered\\",\\"choice\\":\\"move\\"}"}' "$id"`, time.Minute)
	if o.Choice != "move" || len(o.Files) != 1 || o.Files[0] != "/in/operator/a.txt" {
		t.Fatalf("%+v", o)
	}
	if sent, _ := os.ReadFile(filepath.Join(dir, "request")); !bytes.Equal(sent, encode(r)) || !bytes.Contains(sent, []byte("<a> & é")) {
		t.Fatalf("%s", sent)
	}
	if o = try(`echo '{"status":"rejected","operator":"not today"}'`, time.Minute); o.Status != "declined" || o.Reply != "not today" {
		t.Fatalf("%+v", o)
	}
	if o = try(`echo '{"status":"approved"}'`, time.Minute); o.Choice != "move" {
		t.Fatalf("%+v", o)
	}
	if o = try(`echo '{"status":"answered","operator":"yes"}'`, time.Minute); o.Status != "error" {
		t.Fatalf("%+v", o)
	}
	// Accepted before the deadline, delivered just after it.
	if o = try(`sleep 1; echo '{"status":"rejected","operator":"late"}'`, 300*time.Millisecond); o.Status != "declined" {
		t.Fatalf("%+v", o)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	late, _ := overtime(ctx, time.Hour)
	cancel()
	if <-late.Done(); !errors.Is(late.Err(), context.Canceled) {
		t.Fatal(late.Err())
	}
	if o = try(`exec sleep 30`, 50*time.Millisecond); o.Status != "timeout" {
		t.Fatalf("%+v", o)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "log"))
	if !strings.Contains(string(log), "send ubuntu -m -\nwait "+key+"\nwithdraw "+key) {
		t.Fatalf("%s", log)
	}
}

func TestMCP(t *testing.T) {
	in, write := io.Pipe()
	read, out := io.Pipe()
	entered, ended := make(chan struct{}), make(chan struct{})
	wait := block(entered, ended)
	s := &server{out: out, transport: stub(func(ctx context.Context, r Request) (Answer, error) {
		if r.Mode == "text" {
			return wait(ctx, r)
		}
		return pick(ctx, r)
	})}
	finished := make(chan error, 1)
	go func() { finished <- s.serve(context.Background(), in); out.Close() }()
	lines := bufio.NewReader(read)
	next := func() (m struct {
		ID     any
		Error  *struct{ Code int }
		Result struct {
			IsError           bool
			Tools             []struct{ Name string }
			StructuredContent Outcome
			Content           []struct{ Text string }
		}
	}) {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(line, &m); err != nil {
			t.Fatal(err)
		}
		return
	}
	say := func(s string) { io.WriteString(write, s+"\n") }
	call := func(id, args string) {
		say(`{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"interactive_feedback","arguments":` + args + `}}`)
	}
	say(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"codex"}}}`)
	next()
	say(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	say(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if m := next(); len(m.Result.Tools) != 1 || m.Result.Tools[0].Name != toolName {
		t.Fatalf("%+v", m)
	}
	call(`2`, `{"summary":"Which?","options":[{"value":"stay","label":"Stay"},{"value":"move","label":"Move"}]}`)
	if m := next(); m.Result.IsError || m.Result.StructuredContent.Choice != "move" || !strings.HasPrefix(m.Result.Content[0].Text, "CHOICE: move") {
		t.Fatalf("%+v", m)
	}
	call(`3`, `{"summary":"x","mode":"choice"}`)
	if m := next(); !m.Result.IsError {
		t.Fatalf("%+v", m)
	}
	// A waiting call must not block pings, and cancelling it must reach the operator's side.
	call(`"long"`, `{"summary":"Name?"}`)
	<-entered
	say(`{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	if m := next(); m.ID != 4.0 {
		t.Fatalf("%+v", m)
	}
	say(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"long"}}`)
	<-ended
	if m := next(); m.ID != "long" || m.Result.StructuredContent.Status != "cancelled" {
		t.Fatalf("%+v", m)
	}
	entered, ended = make(chan struct{}), make(chan struct{})
	wait = block(entered, ended)
	call(`5`, `{"summary":"Name?"}`)
	<-entered
	write.Close()
	<-ended
	next()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

type stub handler

func (s stub) Ask(ctx context.Context, r Request) (Answer, error) { return s(ctx, r) }
func (s stub) Check(context.Context) (string, error)              { return "", nil }

func TestTerminal(t *testing.T) {
	var out bytes.Buffer
	term := newTerminal(strings.NewReader("9\n2\nbecause\nd\nn\n\nx\nlater\n"), &out)
	r := request(t, "Which?\x1b[2J\u202e", "", choices)
	if a, err := term.answer(context.Background(), r); err != nil || a.Choice != "move" || a.Text != "because" || a.validate(r) != nil {
		t.Fatal(a, err)
	}
	if strings.ContainsAny(out.String(), "\x1b\u202e") {
		t.Fatal("control characters reached the terminal")
	}
	r = request(t, "1. a\n2. b", "", nil)
	if a, err := term.answer(context.Background(), r); err != nil || strings.Join(a.Steps, " ") != "done not-done" {
		t.Fatal(a, err)
	}
	r = request(t, "Name?", "", nil)
	if a, err := term.answer(context.Background(), r); err != nil || a.Status != "declined" || a.Text != "later" {
		t.Fatal(a, err)
	}
	if _, err := term.answer(context.Background(), r); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
}

func TestExpiredRequestsNeverReachTheOperator(t *testing.T) {
	r := request(t, "ok?", "ack", nil)
	r.Expires = time.Now().Add(-time.Second).Format(time.RFC3339)
	h := bounded(func(context.Context, Request) (Answer, error) { t.Error("asked"); return Answer{}, nil })
	if _, err := h(context.Background(), r); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	for body, ok := range map[string]bool{
		`{"transport":"calls","calls":{"target":"ubuntu"}}`: true,
		`{"transport":"spool","spool":{"dir":"/x"}}`:        true,
		`{"transport":"carrier-pigeon"}`:                    false,
		`{"transport":"http","http":{"ulr":"https://x"}}`:   false,
		`{"transport":"command"}`:                           false,
		`{"transport":"calls","calls":{"target":"--help"}}`: false,
	} {
		os.WriteFile(path, []byte(body), 0o600)
		c, _, err := loadConfig(path)
		if err == nil {
			_, err = c.open()
		}
		if (err == nil) != ok {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestRegisterReportsAnEntryTheCLIDidNotKeep(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", home)
	t.Setenv("PATH", home+":/usr/bin:/bin")
	config := filepath.Join(home, "config.toml")
	// Claude forgets the entry. Codex writes it the way its own CLI does.
	os.WriteFile(filepath.Join(home, "claude"), []byte("#!/bin/sh\n[ \"$2\" = add ]\n"), 0o700)
	os.WriteFile(filepath.Join(home, "codex"), []byte("#!/bin/sh\ncase $2 in add) printf '[mcp_servers.human-copilot]\\ncommand = \"x\"\\n' > "+config+" ;; get) test -s "+config+" ;; esac\n"), 0o700)
	err := register(false)
	if err == nil || !strings.Contains(err.Error(), "claude did not keep the entry") || strings.Contains(err.Error(), "codex") {
		t.Fatal(err)
	}
	if saved, _ := os.ReadFile(config); string(saved) != "[mcp_servers.human-copilot]\n"+codexTimeout+"command = \"x\"\n" {
		t.Fatalf("%s", saved)
	}
}
