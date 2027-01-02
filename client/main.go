// Human Copilot client: one static binary that lets a contained agent ask its human operator.
//
// It serves MCP on stdio, or takes one request on the command line, and carries
// it over the transport the installer configured. It opens no listener unless
// `receive` is run. See ../docs/transports.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

var version = "2.0.2"

const usage = `human-copilot asks the human operator over the transport in config.json.

  human-copilot mcp                     serve MCP on stdio (tool interactive_feedback)
  human-copilot ask [OPTIONS] TEXT|-    ask once and print the answer
      --mode checklist|text|choice|ack  --option VALUE=LABEL (repeat)
      --timeout 30m  --label NAME  --json
  human-copilot check                   show the route without asking anyone
  human-copilot register [--remove]     add the MCP server to Claude Code and Codex
  human-copilot receive --listen ADDR [--token-file FILE] [--via CONFIG]
      answer requests in this terminal, or relay them over another config
      ADDR is unix:PATH, tcp:HOST:PORT, http:HOST:PORT or spool:DIR
  human-copilot version

mcp, ask and check take --config FILE. ask exits 0 answered, 3 declined, 4 no answer, 1 error.
`

type optionList []Option

func (o *optionList) String() string { return "" }
func (o *optionList) Set(s string) error {
	value, label, ok := strings.Cut(s, "=")
	if !ok {
		label = value
	}
	*o = append(*o, Option{Value: value, Label: label})
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	code, err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "human-copilot:", err)
		code = 1
	}
	os.Exit(code)
}

func run(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2, nil
	}
	flags := flag.NewFlagSet(args[0], flag.ExitOnError)
	flags.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	config := flags.String("config", "", "")
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0, nil
	case "version", "--version":
		fmt.Println("human-copilot", version)
		return 0, nil
	case "mcp":
		flags.Parse(args[1:])
		c, _, err := loadConfig(*config)
		if err != nil {
			return 1, err
		}
		t, err := c.open()
		if err != nil {
			return 1, err
		}
		s := &server{transport: t, label: c.Label, out: os.Stdout}
		// A signal must end the blocked stdin read as well as the open calls.
		in, feed := io.Pipe()
		go func() { _, err := io.Copy(feed, os.Stdin); feed.CloseWithError(err) }()
		context.AfterFunc(ctx, func() { feed.Close() })
		return 0, s.serve(ctx, in)
	case "ask":
		return askOnce(ctx, flags, config, args[1:])
	case "check":
		flags.Parse(args[1:])
		c, path, err := loadConfig(*config)
		if err != nil {
			return 1, err
		}
		t, err := c.open()
		if err != nil {
			return 1, err
		}
		ctx, stop := context.WithTimeout(ctx, 20*time.Second)
		defer stop()
		route, err := t.Check(ctx)
		if err != nil {
			return 1, err
		}
		if path == "" {
			path = "built-in default"
		}
		fmt.Printf("ready: %s (%s)\n", route, path)
		return 0, nil
	case "register":
		remove := flags.Bool("remove", false, "")
		flags.Parse(args[1:])
		return 0, register(*remove)
	case "receive":
		listen, token, via := flags.String("listen", "", ""), flags.String("token-file", "", ""), flags.String("via", "", "")
		flags.Parse(args[1:])
		h := handler(nil)
		if *via != "" {
			c, _, err := loadConfig(*via)
			if err != nil {
				return 1, err
			}
			t, err := c.open()
			if err != nil {
				return 1, err
			}
			h = t.Ask
		} else {
			h = newTerminal(os.Stdin, os.Stdout).answer
		}
		fmt.Fprintln(os.Stderr, "waiting for requests on", *listen)
		return 0, receive(ctx, *listen, *token, h)
	}
	fmt.Fprint(os.Stderr, usage)
	return 2, nil
}

func askOnce(ctx context.Context, flags *flag.FlagSet, config *string, args []string) (int, error) {
	var options optionList
	mode, label := flags.String("mode", "", ""), flags.String("label", "", "")
	timeout, asJSON := flags.Duration("timeout", defaultTimeout, ""), flags.Bool("json", false, "")
	flags.Var(&options, "option", "")
	flags.Parse(args)
	summary := strings.Join(flags.Args(), " ")
	if summary == "-" {
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, maxMessage))
		if err != nil {
			return 1, err
		}
		summary = string(raw)
	}
	if *timeout < time.Second || *timeout > maxTimeout {
		return 1, fmt.Errorf("--timeout must be between 1s and %s", maxTimeout)
	}
	c, _, err := loadConfig(*config)
	if err != nil {
		return 1, err
	}
	t, err := c.open()
	if err != nil {
		return 1, err
	}
	if *label != "" {
		c.Label = *label
	}
	r, err := newRequest(summary, *mode, (&server{label: c.Label, client: "shell"}).from(), options, *timeout)
	if err != nil {
		return 1, err
	}
	o := ask(ctx, t, r, *timeout)
	if *asJSON {
		os.Stdout.Write(encode(o))
	} else {
		fmt.Println(o.Text)
	}
	return map[string]int{"answered": 0, "declined": 3, "timeout": 4, "cancelled": 4}[o.Status] + map[bool]int{true: 1}[o.Status == "error"], nil
}
