package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const nativeSkill = `---
name: context-drop
description: Use cdrop to identify this session and discover and invoke the selected Context Drop relay's tools.
---

Run ` + "`cdrop whoami --json`" + ` for local identity. Use ` + "`cdrop mods`" + ` to discover
available methods, then ` + "`cdrop MOD METHOD --help`" + ` for their arguments.
Only contact a relay or send data when the user authorizes it. Never share
profile files, relay tokens, or private session content without authorization.
`

const codexRule = `prefix_rule(pattern = ["cdrop"], decision = "allow")` + "\n"

func configureHarnesses() ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	harnesses := []struct{ binary, dir string }{
		{"claude", cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude"))},
		{"codex", cmp.Or(os.Getenv("CODEX_HOME"), filepath.Join(home, ".codex"))},
		{"pi", cmp.Or(os.Getenv("PI_CODING_AGENT_DIR"), filepath.Join(home, ".pi", "agent"))},
		{"opencode", filepath.Join(cmp.Or(os.Getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config")), "opencode")},
		{"agy", filepath.Join(home, ".gemini", "config")},
	}
	configured := []string{}
	for _, h := range harnesses {
		if _, err := exec.LookPath(h.binary); err != nil {
			continue
		}
		switch h.binary {
		case "claude":
			err = allowCommands(h.dir, "Bash(cdrop:*)", "mcp__context-drop__*")
		case "agy":
			err = allowCommands(filepath.Join(home, ".gemini", "antigravity-cli"), "command(cdrop)", "mcp(context-drop/*)")
		case "codex":
			err = configureFile(h.dir, "rules/context-drop.rules", func(old []byte) ([]byte, error) {
				for line := range bytes.Lines(old) {
					if strings.TrimSpace(string(line)) == strings.TrimSpace(codexRule) {
						return old, nil
					}
				}
				if len(old) > 0 && old[len(old)-1] != '\n' {
					old = append(old, '\n')
				}
				return append(old, codexRule...), nil
			})
		}
		if err == nil {
			err = configureFile(h.dir, "skills/context-drop/SKILL.md", func(old []byte) ([]byte, error) {
				// Never claim a user's skill.
				if old != nil {
					return old, nil
				}
				return []byte(nativeSkill), nil
			})
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", h.binary, err)
		}
		configured = append(configured, h.binary)
	}
	return configured, nil
}

func allowCommands(dir string, rules ...string) error {
	return configureFile(dir, "settings.json", func(old []byte) ([]byte, error) {
		// Keep unrelated fields (including large integers) as opaque JSON.
		root, permissions := map[string]json.RawMessage{}, map[string]json.RawMessage{}
		var allow []string
		invalid := errors.New("invalid settings.json or permissions.allow; file left unchanged")
		if old != nil && (json.Unmarshal(old, &root) != nil || root == nil) {
			return nil, invalid
		}
		if raw, ok := root["permissions"]; ok && (json.Unmarshal(raw, &permissions) != nil || permissions == nil) {
			return nil, invalid
		}
		if raw, ok := permissions["allow"]; ok && (json.Unmarshal(raw, &allow) != nil || allow == nil) {
			return nil, invalid
		}
		before := len(allow)
		for _, rule := range rules {
			if !slices.Contains(allow, rule) {
				allow = append(allow, rule)
			}
		}
		if len(allow) == before {
			return old, nil
		}
		permissions["allow"], _ = json.Marshal(allow)
		root["permissions"], _ = json.Marshal(permissions)
		data, err := json.MarshalIndent(root, "", "  ")
		return append(data, '\n'), err
	})
}

// Commit one change at a time. Reject links and shared writable directories;
// a failed or interrupted setup can safely be retried without truncating files.
func configureFile(dir, relative string, change func([]byte) ([]byte, error)) error {
	if !filepath.IsAbs(dir) {
		return errors.New("expected absolute harness config directory")
	}
	path := filepath.Join(dir, relative)
	parts := strings.Split(relative, "/")
	for _, part := range append([]string{""}, parts[:len(parts)-1]...) {
		dir = filepath.Join(dir, part)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			return fmt.Errorf("unsafe harness directory %s", dir)
		}
	}
	var old []byte
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("unsafe harness file %s", path)
		}
		old, err = os.ReadFile(path)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := change(old)
	if err != nil || bytes.Equal(data, old) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cdrop-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if info == nil {
		return os.Link(tmp.Name(), path)
	}
	return os.Rename(tmp.Name(), path)
}
