package main

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"
	"time"
)

// cdrop owns all durable state. Only project the fields needed for a local
// decision; session transcripts, prompts and project files never enter the UI.
type session struct {
	ID      string `json:"id"`
	Agent   string `json:"agent"`
	Cwd     string `json:"cwd"`
	Network string `json:"network"`
	Status  string `json:"status"`
	App     string `json:"app,omitempty"`
}
type identity struct {
	Org     string `json:"org"`
	Machine string `json:"machine"`
}
type sharing struct {
	identity
	Folders []string `json:"folders"`
}
type agent struct {
	Name     string   `json:"name"`
	ID       string   `json:"agent"`
	Tools    []string `json:"tools"`
	Machines []string `json:"machines"`
	Personal bool     `json:"personal"`
}
type workspace struct {
	sharing
	Sessions []session `json:"sessions"`
	Agents   []agent   `json:"agents"`
	Online   bool      `json:"online"`
	Accept   string    `json:"accept"`
	State    string    `json:"state"`
	Bundled  bool      `json:"bundled,omitempty"`
}
type change struct {
	identity
	Account string `json:"account"`
	Kind    string `json:"kind"`
	Target  string `json:"target"`
	Folder  string `json:"folder"`
	Accept  string `json:"accept"`
}

type command func(context.Context, ...string) ([]byte, error)

func (cmd command) read(ctx context.Context, dest any, args ...string) error {
	out, err := cmd(ctx, append(args, "--json")...)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(out, dest); err != nil {
		return errors.New("Could not read the computer settings. Update cdrop and refresh.")
	}
	return nil
}

var (
	errMissing = errors.New("Install cdrop on this computer first.")
	errJoin    = errors.New("Join your workspace on this computer first.")
	errStale   = errors.New("The selection changed. Refresh and review it again.")
)

func (cmd command) shares(ctx context.Context) (sharing, error) {
	var s sharing
	err := cmd.read(ctx, &s, "share")
	if err == nil && (s.Org == "" || s.Machine == "") {
		err = errStale
	}
	return s, err
}

func (cmd command) sessions(ctx context.Context) ([]session, error) {
	var list []session
	err := cmd.read(ctx, &list, "list", "--local", "--all", "--top-level")
	return list, err
}

func (cmd command) snapshot(ctx context.Context) (workspace, error) {
	var w workspace
	var err error
	w.sharing, err = cmd.shares(ctx)
	switch {
	case errors.Is(err, errJoin):
		w.State = "join"
		return w, nil
	case errors.Is(err, errMissing):
		w.State = "install"
		w.Bundled = hasBundle()
		return w, nil
	case err != nil:
		return w, err
	}
	w.Sessions, err = cmd.sessions(ctx)
	if err != nil {
		return w, err
	}
	w.State = "ready"
	// A server outage must not prevent a local revoke.
	network, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var machines []struct {
		Name, Accept string
		Online       bool
	}
	if cmd.read(network, &machines, "machines") == nil {
		for _, m := range machines {
			if m.Name == w.Machine {
				w.Online = m.Online
				w.Accept = m.Accept
			}
		}
	}
	var catalog struct{ Agents []agent }
	if w.Online && cmd.read(network, &catalog, "agent", "list") == nil {
		w.Agents = catalog.Agents
	}
	return w, nil
}

// cdrop takes Unix paths on both macOS and WSL. Never offer system-wide
// sharing. A new rule comes from the native chooser, not a URL.
func usableFolder(folder string) bool {
	return path.IsAbs(folder) && folder != "/" && path.Clean(folder) == folder && folder == strings.TrimSpace(folder) &&
		!strings.ContainsAny(folder, "\x00\r\n")
}

func (cmd command) apply(ctx context.Context, c change, picked string) (string, error) {
	s, err := cmd.shares(ctx)
	if err != nil {
		return "", err
	}
	if c.identity != s.identity {
		return "", errStale
	}
	var args []string
	switch c.Kind {
	case "connect-app":
		return cmd.connectApp(ctx, c.Target)
	case "share-session", "unshare-session":
		list, err := cmd.sessions(ctx)
		if err != nil {
			return "", err
		}
		for _, v := range list {
			if v.ID != c.Target || v.Cwd != c.Folder || v.ID == "" || v.ID == "self" || v.ID == "." || v.ID == ".." || v.ID == "~" || strings.ContainsAny(v.ID, "/\\") || strings.HasPrefix(v.ID, "-") {
				continue
			}
			if c.Kind == "share-session" && v.Network == "" {
				args = []string{"share", v.ID}
			}
			if c.Kind == "unshare-session" && v.Network == "added" {
				args = []string{"unshare", v.ID}
			}
			break
		}
	case "share-folder":
		if c.Folder == picked && usableFolder(c.Folder) && !slices.Contains(s.Folders, c.Folder) {
			args = []string{"share", c.Folder}
		}
	case "unshare-folder":
		if slices.Contains(s.Folders, c.Folder) && path.IsAbs(c.Folder) {
			args = []string{"unshare", c.Folder}
		}
	case "allow-start", "revoke-start":
		var catalog struct{ Agents []agent }
		if err := cmd.read(ctx, &catalog, "agent", "list"); err != nil {
			return "", err
		}
		for _, a := range catalog.Agents {
			if a.ID == "" || a.ID != c.Target || a.Name == "" || strings.HasPrefix(a.Name, "-") {
				continue
			}
			if c.Kind == "revoke-start" {
				args = []string{"agent", "start-here", a.Name, "--off"}
			} else if c.Folder == picked && usableFolder(c.Folder) && slices.Contains(a.Tools, "start_agent") {
				args = []string{"agent", "start-here", a.Name, c.Folder, "--no-args"}
			}
			break
		}
	}
	if len(args) == 0 {
		return "", errStale
	}
	out, err := cmd(ctx, args...)
	if err != nil {
		return "", err
	}
	// start-here may warn about broader machine settings after a revoke.
	return strings.TrimSpace(string(out)), nil
}
