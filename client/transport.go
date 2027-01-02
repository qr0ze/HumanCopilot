// Transports for other products: a command, an HTTP endpoint, a socket or a shared folder.
// Cancelling the context withdraws the request upstream.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type Transport interface {
	Ask(context.Context, Request) (Answer, error)
	// Check reports the route without sending a request to a human.
	Check(context.Context) (string, error)
}

func commandError(ctx context.Context, name string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return fmt.Errorf("%s: %s", name, printable(strings.TrimSpace(string(exit.Stderr)), 500))
	}
	return fmt.Errorf("%s: %w", name, err)
}

// CommandConfig.Argv runs without a shell. It reads the request on stdin and prints the answer.
type CommandConfig struct {
	Argv []string `json:"argv,omitempty"`
}

type command []string

func newCommand(c CommandConfig) (Transport, error) {
	if len(c.Argv) == 0 || c.Argv[0] == "" {
		return nil, errors.New("command.argv needs a program")
	}
	return command(append([]string{expand(c.Argv[0])}, c.Argv[1:]...)), nil
}

func (t command) Check(context.Context) (string, error) {
	path, err := exec.LookPath(t[0])
	return "command " + path, err
}

func (t command) Ask(ctx context.Context, r Request) (Answer, error) {
	cmd := exec.CommandContext(ctx, t[0], t[1:]...)
	cmd.Stdin = bytes.NewReader(encode(r))
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return Answer{}, commandError(ctx, t[0], err)
	}
	return readAnswer(bytes.NewReader(out), r)
}

func readAnswer(src io.Reader, r Request) (Answer, error) {
	var a Answer
	if err := decode(src, &a); err != nil {
		return a, fmt.Errorf("unreadable answer: %w", err)
	}
	return a, a.validate(r)
}

// HTTPConfig.Proxy accepts http, https, socks5 and socks5h URLs. Without it the
// standard HTTP_PROXY, HTTPS_PROXY and NO_PROXY variables apply.
type HTTPConfig struct {
	URL       string            `json:"url,omitempty"`
	Proxy     string            `json:"proxy,omitempty"`
	TokenFile string            `json:"token_file,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	CAFile    string            `json:"ca_file,omitempty"`
	Plaintext bool              `json:"allow_plaintext_token,omitempty"`
}

type httpTransport struct {
	base    string
	headers http.Header
	client  *http.Client
	retry   time.Duration
}

func newHTTP(c HTTPConfig) (Transport, error) {
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return nil, errors.New("http.url must be an http or https URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("http.url cannot carry credentials, a query or a fragment; use token_file or headers")
	}
	headers := http.Header{}
	for k, v := range c.Headers {
		headers.Set(k, v)
	}
	if c.TokenFile != "" {
		token, err := readToken(c.TokenFile)
		if err != nil {
			return nil, err
		}
		headers.Set("Authorization", "Bearer "+token)
	}
	if len(headers) > 0 && u.Scheme == "http" && !loopback(u.Hostname()) && !c.Plaintext {
		return nil, errors.New("refusing to send credentials over plain http; use https or set allow_plaintext_token on a private link")
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	if c.Proxy != "" {
		p, err := url.Parse(c.Proxy)
		if err != nil || p.Host == "" {
			return nil, errors.New("http.proxy must be a proxy URL")
		}
		switch p.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, errors.New("http.proxy must use http, https, socks5 or socks5h")
		}
		base.Proxy = http.ProxyURL(p)
	}
	if c.CAFile != "" {
		pem, err := os.ReadFile(expand(c.CAFile))
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("http.ca_file holds no certificate")
		}
		base.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	// A redirect could carry the request and its credentials to another host.
	client := &http.Client{Transport: base, Timeout: 90 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &httpTransport{strings.TrimRight(c.URL, "/"), headers, client, time.Second}, nil
}

func readToken(path string) (string, error) {
	raw, err := os.ReadFile(expand(path))
	token := strings.TrimSpace(string(raw))
	if err == nil && (len(token) < 16 || strings.ContainsAny(token, " \r\n\t")) {
		err = errors.New("the token file needs one token of at least 16 characters")
	}
	return token, err
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func (t *httpTransport) call(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, t.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = t.headers.Clone()
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return t.client.Do(req)
}

func (t *httpTransport) Check(ctx context.Context) (string, error) {
	res, err := t.call(ctx, http.MethodGet, "/"+strings.Repeat("0", 32), nil)
	if err != nil {
		return "", err
	}
	res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return "http to " + t.base, nil
	}
	return "", fmt.Errorf("%s answered %s to an unknown request; expected 404", t.base, res.Status)
}

// Ask submits once, then long-polls. The request ID makes a repeated POST safe.
func (t *httpTransport) Ask(ctx context.Context, r Request) (Answer, error) {
	a, err := t.exchange(ctx, r)
	if err != nil {
		release, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		if res, e := t.call(release, http.MethodDelete, "/"+r.ID, nil); e == nil {
			res.Body.Close()
		}
	}
	return a, err
}

func (t *httpTransport) exchange(ctx context.Context, r Request) (Answer, error) {
	method, path, body := http.MethodPost, "", encode(r)
	failures := 0
	for {
		started := time.Now()
		res, err := t.call(ctx, method, path, body)
		if ctx.Err() != nil {
			return Answer{}, ctx.Err()
		}
		if err == nil {
			switch {
			case res.StatusCode == http.StatusOK:
				defer res.Body.Close()
				return readAnswer(res.Body, r)
			case res.StatusCode == http.StatusAccepted:
				method, path, body, failures = http.MethodGet, "/"+r.ID, nil, 0
			case res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests:
				err = errors.New(res.Status)
			default:
				text, _ := io.ReadAll(io.LimitReader(res.Body, 300))
				res.Body.Close()
				return Answer{}, fmt.Errorf("upstream refused the request: %s %s", res.Status, printable(strings.TrimSpace(string(text)), 300))
			}
			res.Body.Close()
		}
		if err != nil {
			failures++
			// A question nobody received fails early. One that is with the operator keeps waiting.
			if method == http.MethodPost && failures >= 4 {
				return Answer{}, err
			}
		}
		pause := t.retry * time.Duration(1<<min(failures, 5))
		if failures == 0 {
			pause = t.retry - time.Since(started)
		}
		select {
		case <-ctx.Done():
			return Answer{}, ctx.Err()
		case <-time.After(pause):
		}
	}
}

// SocketConfig.Address is unix:PATH or tcp:HOST:PORT. TCP has no authentication or encryption.
type SocketConfig struct {
	Address string `json:"address,omitempty"`
}

type socket struct{ network, address string }

func newSocket(c SocketConfig) (Transport, error) { return parseSocket(c.Address) }

func parseSocket(address string) (socket, error) {
	network, rest, _ := strings.Cut(address, ":")
	if rest == "" || network != "unix" && network != "tcp" {
		return socket{}, errors.New("a socket address is unix:PATH or tcp:HOST:PORT")
	}
	if network == "unix" {
		rest = expand(rest)
	}
	return socket{network, rest}, nil
}

func (t socket) Check(ctx context.Context) (string, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, t.network, t.address)
	if err != nil {
		return "", err
	}
	return "socket " + t.network + ":" + t.address, conn.Close()
}

// Ask holds one connection per request. Closing it withdraws the request.
func (t socket) Ask(ctx context.Context, r Request) (Answer, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, t.network, t.address)
	if err != nil {
		return Answer{}, err
	}
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	defer conn.Close()
	if _, err = conn.Write(encode(r)); err == nil {
		var line []byte
		line, err = readLine(conn)
		if err == nil {
			return readAnswer(bytes.NewReader(line), r)
		}
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return Answer{}, err
}

func readLine(src io.Reader) ([]byte, error) {
	line, err := bufio.NewReader(io.LimitReader(src, maxMessage)).ReadBytes('\n')
	if err == io.EOF {
		err = errors.New("the connection closed without a complete message")
	}
	return line, err
}

// SpoolConfig.Dir is a folder both sides can write: requests/ID.json and answers/ID.json.
type SpoolConfig struct {
	Dir string `json:"dir,omitempty"`
}

type spool struct{ dir string }

// Shared mounts do not deliver file events across every kernel boundary, so the spool is polled.
const spoolPoll = 500 * time.Millisecond

func newSpool(c SpoolConfig) (Transport, error) {
	if !filepath.IsAbs(expand(c.Dir)) {
		return nil, errors.New("spool.dir must be an absolute path")
	}
	return spool{expand(c.Dir)}, nil
}

func (t spool) Check(context.Context) (string, error) {
	info, err := os.Stat(t.dir)
	if err == nil && !info.IsDir() {
		err = errors.New(t.dir + " is not a folder")
	}
	return "spool " + t.dir, err
}

func (t spool) path(kind, id string) string { return filepath.Join(t.dir, kind, id+".json") }

func (t spool) write(kind, id string, v any) error {
	folder := filepath.Join(t.dir, kind)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(folder, ".new-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(encode(v))
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), t.path(kind, id))
}

func (t spool) read(kind, id string, v any) error {
	f, err := os.OpenFile(t.path(kind, id), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return decode(f, v)
}

func (t spool) Ask(ctx context.Context, r Request) (Answer, error) {
	if err := t.write("requests", r.ID, r); err != nil {
		return Answer{}, err
	}
	defer os.Remove(t.path("requests", r.ID))
	tick := time.NewTicker(spoolPoll)
	defer tick.Stop()
	for {
		var a Answer
		err := t.read("answers", r.ID, &a)
		if err == nil {
			os.Remove(t.path("answers", r.ID))
			return a, a.validate(r)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return Answer{}, fmt.Errorf("unreadable answer: %w", err)
		}
		select {
		case <-ctx.Done():
			return Answer{}, ctx.Err()
		case <-tick.C:
		}
	}
}
