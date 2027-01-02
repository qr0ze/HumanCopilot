// Register the MCP server with the agent CLIs found on PATH, using their own commands.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const serverName = "human-copilot"

// Codex ends MCP calls after 60 seconds unless the server entry says otherwise.
const codexTimeout = "tool_timeout_sec = 86400\n"

func register(remove bool) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	// Keep a stable link such as /opt/.../current/bin/human-copilot across updates.
	if path, err := exec.LookPath(serverName); err == nil {
		if a, e1 := filepath.EvalSymlinks(path); e1 == nil && a == self {
			if path, err = filepath.Abs(path); err == nil {
				self = path
			}
		}
	}
	found := false
	var failed []error
	for _, cli := range []string{"claude", "codex"} {
		if _, err := exec.LookPath(cli); err != nil {
			continue
		}
		found = true
		scope := []string{}
		if cli == "claude" {
			scope = []string{"--scope", "user"}
		}
		// Neither CLI replaces an entry in place, so a missing one is expected here.
		exec.Command(cli, append([]string{"mcp", "remove", serverName}, scope...)...).Run()
		if remove {
			fmt.Println(cli + ": removed")
			continue
		}
		args := append([]string{"mcp", "add"}, scope...)
		if out, err := exec.Command(cli, append(args, serverName, "--", self, "mcp")...).CombinedOutput(); err != nil {
			failed = append(failed, fmt.Errorf("%s mcp add: %s", cli, strings.TrimSpace(string(out))))
			continue
		}
		// A wrapper may run the CLI on temporary settings, which reports success and keeps nothing.
		if exec.Command(cli, "mcp", "get", serverName).Run() != nil {
			failed = append(failed, fmt.Errorf("%s did not keep the entry. Add an MCP server to its settings with command %s and argument mcp", cli, self))
			continue
		}
		if cli == "codex" {
			if err := allowLongCalls(); err != nil {
				failed = append(failed, err)
				continue
			}
		}
		fmt.Println(cli + ": registered. Restart open sessions to load it.")
	}
	if !found {
		return errors.New("no claude or codex command found. For another MCP client run: " + self + " mcp")
	}
	return errors.Join(failed...)
}

func allowLongCalls() error {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		home = expand("~/.codex")
	}
	path, err := filepath.EvalSymlinks(filepath.Join(home, "config.toml"))
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	header := "[mcp_servers." + serverName + "]\n"
	before, after, ok := strings.Cut(string(raw), header)
	if !ok {
		return fmt.Errorf("add %q under the %s entry in %s", strings.TrimSpace(codexTimeout), serverName, path)
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".human-copilot-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(before + header + codexTimeout + after)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
