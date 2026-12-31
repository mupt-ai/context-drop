package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// openCodeProvider talks to the OpenCode background service through
// `opencode api`. A session is live while it is running, or while an OpenCode
// client process in the session's directory has viewed it since that client
// started.
type openCodeProvider struct{}

func (openCodeProvider) Kind() string { return agentapi.OpenCode }

type openCodeSession struct {
	ID       string `json:"id"`
	ParentID string `json:"parentID"`
	// Fork names the session this one was forked from (/fork, `opencode run --fork`). A subagent's
	// session has ParentID instead and no Fork.
	Fork *struct {
		SessionID string `json:"sessionID"`
	} `json:"fork"`
	Title string `json:"title"`
	Time  struct {
		Created float64 `json:"created"`
		Updated float64 `json:"updated"`
		Viewed  float64 `json:"viewed"`
	} `json:"time"`
	Location struct {
		Directory string `json:"directory"`
	} `json:"location"`
}

// bin is the opencode command to run, or "" when there is none. Context Drop's daemon runs as a
// service with the PATH it was installed with, which often lacks ~/.opencode/bin: OpenCode's
// installer puts the command there and adds that folder to PATH only in the shell's startup file.
// The running OpenCode service's own executable is used then, and failing that the installer's.
func (openCodeProvider) bin(ctx context.Context, env *Env) string {
	name := env.Bin("opencode")
	if name != "opencode" {
		return name
	}
	if _, err := exec.LookPath(name); err == nil {
		return name
	}
	if procs, err := env.Procs(ctx); err == nil {
		for _, proc := range procs {
			f := strings.Fields(proc.Command)
			if len(f) > 1 && f[1] == "serve" && filepath.IsAbs(f[0]) && filepath.Base(f[0]) == "opencode" {
				return f[0]
			}
		}
	}
	if installed := env.path(".opencode", "bin", "opencode"); isExecutable(installed) {
		return installed
	}
	return ""
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

func (p openCodeProvider) api(ctx context.Context, env *Env, out any, method, path string, body any) error {
	args := []string{"api", method, path}
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		args = append(args, "-d", string(data))
	}
	bin := p.bin(ctx, env)
	if bin == "" {
		return fmt.Errorf("opencode is not on PATH")
	}
	raw, err := env.Run(ctx, nil, bin, args...)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("opencode api %s %s: unexpected response: %s", method, path, oneLine(string(raw), 200))
	}
	return nil
}

func (p openCodeProvider) Discover(ctx context.Context, env *Env) ([]Session, error) {
	procs, err := env.Procs(ctx)
	if err != nil {
		return nil, err
	}
	serviceUp := false
	var clients []Process
	for _, proc := range procs {
		if !strings.HasPrefix(commandBase(proc.Command), "opencode") {
			continue
		}
		fields := strings.Fields(proc.Command)
		sub := ""
		if len(fields) > 1 {
			sub = fields[1]
		}
		switch sub {
		case "serve":
			serviceUp = true
		case "api", "service", "upgrade", "update", "auth", "models", "mcp", "plugin", "stats", "debug", "session", "acp":
		default:
			clients = append(clients, proc)
		}
	}
	if !serviceUp {
		return nil, nil // never start the background service just to look
	}
	if p.bin(ctx, env) == "" {
		return nil, nil
	}
	var active struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := p.api(ctx, env, &active, "GET", "/api/session/active", nil); err != nil {
		return nil, err
	}
	var list struct {
		Data []openCodeSession `json:"data"`
	}
	if err := p.api(ctx, env, &list, "GET", "/api/session?limit=200", nil); err != nil {
		return nil, err
	}
	clientStart := map[string]time.Time{} // directory -> earliest client start
	if len(clients) > 0 {
		pids := make([]int, len(clients))
		for i, c := range clients {
			pids[i] = c.PID
		}
		cwds, _ := env.Cwds(ctx, pids)
		for _, c := range clients {
			dir := canonicalDir(cwds[c.PID])
			if dir == "" {
				continue
			}
			if t, ok := clientStart[dir]; !ok || c.Start.Before(t) {
				clientStart[dir] = c.Start
			}
		}
	}
	isLive := func(s openCodeSession) bool {
		if _, ok := active.Data[s.ID]; ok {
			return true
		}
		start, ok := clientStart[canonicalDir(s.Location.Directory)]
		if !ok {
			return false
		}
		seen := millis(maxFloat(s.Time.Viewed, s.Time.Updated))
		return !seen.Before(start.Add(-5 * time.Second))
	}
	for _, oc := range list.Data {
		openCodeRememberFork(oc)
	}
	var sessions []Session
	for _, oc := range list.Data {
		if oc.ParentID != "" || !isLive(oc) {
			continue
		}
		root := p.session(oc, active.Data)
		sessions = append(sessions, root)
		var children struct {
			Data []openCodeSession `json:"data"`
		}
		if err := p.api(ctx, env, &children, "GET", "/api/session?limit=200&parentID="+url.QueryEscape(oc.ID), nil); err != nil {
			continue
		}
		for _, child := range children.Data {
			if child.ParentID != oc.ID {
				continue
			}
			_, running := active.Data[child.ID]
			if !running && millis(child.Time.Updated).Before(millis(oc.Time.Viewed).Add(-time.Hour)) {
				continue
			}
			s := p.session(child, active.Data)
			s.Subagent = true
			s.ParentNativeID = oc.ID
			s.ParentID = root.ID
			sessions = append(sessions, s)
		}
	}
	return sessions, nil
}

func (openCodeProvider) session(oc openCodeSession, active map[string]json.RawMessage) Session {
	status := agentapi.StatusIdle
	if _, ok := active[oc.ID]; ok {
		status = agentapi.StatusWorking
	}
	return Session{
		ID:        agentapi.MakeID(agentapi.OpenCode, oc.ID),
		Agent:     agentapi.OpenCode,
		NativeID:  oc.ID,
		Title:     oc.Title,
		Cwd:       oc.Location.Directory,
		Status:    status,
		StartedAt: millis(oc.Time.Created),
		UpdatedAt: millis(oc.Time.Updated),
		Delivery:  "opencode api prompt",
	}
}

func (p openCodeProvider) Transcript(ctx context.Context, env *Env, s Session) ([]Message, error) {
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	if err := p.api(ctx, env, &resp, "GET", "/api/session/"+url.PathEscape(s.NativeID)+"/message?limit=200&order=desc", nil); err != nil {
		return nil, err
	}
	rows := resp.Data
	sort.SliceStable(rows, func(i, j int) bool {
		return num(obj(rows[i], "time"), "created") < num(obj(rows[j], "time"), "created")
	})
	var msgs []Message
	for _, row := range rows {
		t := millis(num(obj(row, "time"), "created"))
		switch str(row, "type") {
		case "user":
			msgs = appendMessage(msgs, "user", str(row, "text"), t)
		case "assistant":
			if blocks, ok := row["content"].([]any); ok {
				msgs = contentMessages(msgs, nil, "assistant", blocks, t)
			}
		}
	}
	return msgs, nil
}

// openCodeTool summarizes an OpenCode tool block, which holds the call's input and, once it has run,
// its output or error.
func openCodeTool(b map[string]any) *Tool {
	state := obj(b, "state")
	tool := newTool(firstNonEmpty(str(b, "name"), str(b, "tool")), state["input"])
	switch str(state, "status") {
	case "completed":
		tool.setResult(blockText(state["content"], "text"), false)
	case "error":
		tool.setResult(str(state, "error", "message"), true)
	}
	return tool
}

// Send admits text as a steer: a running turn takes it at its next step
// boundary, after the tool calls in flight, without being interrupted.
//
// A turn can also be running in a process other than the background service:
// `opencode --standalone` (which `dari opencode` runs) drives the session from
// a private server that shares the session store. The service would then start
// a second run of its own for the message, which fails without the private
// server's model and disrupts the running turn. With resume false the message
// only waits in the session's inbox, and the running turn takes it at its next
// step boundary.
func (p openCodeProvider) Send(ctx context.Context, env *Env, s Session, text string, _ SendOptions) (Delivery, error) {
	body := map[string]any{"text": text, "delivery": "steer"}
	if p.runningElsewhere(ctx, env, s.NativeID) {
		body["resume"] = false
	}
	return delivery(agentapi.DeliveryOpenCodeAPI, "", p.api(ctx, env, nil, "POST", "/api/session/"+url.PathEscape(s.NativeID)+"/prompt", body))
}

// runningElsewhere reports whether a turn of the session is under way in a
// process other than the background service: the service does not run it,
// yet its newest message is not the idle marker that ends every turn.
func (p openCodeProvider) runningElsewhere(ctx context.Context, env *Env, id string) bool {
	var active struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := p.api(ctx, env, &active, "GET", "/api/session/active", nil); err != nil {
		return false
	}
	if _, ok := active.Data[id]; ok {
		return false
	}
	var newest struct {
		Data []struct {
			Type string `json:"type"`
		} `json:"data"`
	}
	if err := p.api(ctx, env, &newest, "GET", "/api/session/"+url.PathEscape(id)+"/message?limit=1&order=desc", nil); err != nil {
		return false
	}
	return len(newest.Data) > 0 && newest.Data[0].Type != "idle"
}

func canonicalDir(dir string) string {
	if dir == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return filepath.Clean(dir)
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
