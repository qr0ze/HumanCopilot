// Installer-owned settings. The first file found wins: $HUMAN_COPILOT_CONFIG,
// ~/.config/human-copilot/config.json, then /etc/human-copilot/config.json.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const systemConfig = "/etc/human-copilot/config.json"

type Config struct {
	Transport string        `json:"transport"`
	Label     string        `json:"label,omitempty"`
	Calls     CallsConfig   `json:"calls,omitzero"`
	Command   CommandConfig `json:"command,omitzero"`
	HTTP      HTTPConfig    `json:"http,omitzero"`
	Socket    SocketConfig  `json:"socket,omitzero"`
	Spool     SpoolConfig   `json:"spool,omitzero"`
}

func expand(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return path
}

// loadConfig returns the settings and the file they came from ("" for the built-in calls default).
func loadConfig(explicit string) (Config, string, error) {
	if explicit == "" {
		explicit = os.Getenv("HUMAN_COPILOT_CONFIG")
	}
	paths := []string{explicit}
	if explicit == "" {
		paths = []string{expand("~/.config/human-copilot/config.json"), systemConfig}
	}
	for _, path := range paths {
		raw, err := os.ReadFile(expand(path))
		if errors.Is(err, fs.ErrNotExist) && explicit == "" {
			continue
		}
		if err != nil {
			return Config{}, path, err
		}
		var c Config
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&c); err != nil {
			return c, path, fmt.Errorf("%s: %w", path, err)
		}
		return c, path, nil
	}
	if _, err := os.Stat(expand(defaultCalls)); err == nil {
		return Config{Transport: "calls"}, "", nil
	}
	return Config{}, "", fmt.Errorf("no transport configured. Create ~/.config/human-copilot/config.json or %s", systemConfig)
}

func (c Config) open() (Transport, error) {
	switch c.Transport {
	case "calls":
		return newCalls(c.Calls)
	case "command":
		return newCommand(c.Command)
	case "http":
		return newHTTP(c.HTTP)
	case "socket":
		return newSocket(c.Socket)
	case "spool":
		return newSpool(c.Spool)
	}
	return nil, fmt.Errorf("transport must be calls, command, http, socket or spool (got %q)", c.Transport)
}
