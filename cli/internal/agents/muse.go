package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// museProvider finds Muse Code sessions through `muse sessions --json`, reads
// the transcript each session writes under Muse's data directory, and sends
// messages into the session's terminal pane. Muse accepts a message only from
// inside another Muse session, so a pane is the channel for everyone else.
type museProvider struct{}

func (museProvider) Kind() string { return Muse }

// museDataDir is Muse's data directory: $XDG_DATA_HOME/muse, else ~/.local/share/muse.
func (e *Env) museDataDir() string {
	if dir := e.Getenv("XDG_DATA_HOME"); dir != "" {
		return filepath.Join(dir, "muse")
	}
	return e.path(".local", "share", "muse")
}

// museListed is one row of `muse sessions --json`.
type museListed struct {
	SessionID      string `json:"sessionId"`
	Name           string `json:"name"`
	WorkspaceLabel string `json:"workspaceLabel"`
}

// museTranscript finds the session.jsonl of a session. Sessions are stored
// under sessions/YYYY/MM/DD/<id>/.
func (e *Env) museTranscript(id string) string {
	matches, _ := filepath.Glob(filepath.Join(e.museDataDir(), "sessions", "*", "*", "*", id, "session.jsonl"))
	if len(matches) == 0 {
		return ""
	}
	sort.Strings(matches)
	return matches[len(matches)-1]
}

// museRegistryPID returns the process ID Muse records for a live session in
// its runtime registry, or 0.
func (e *Env) museRegistryPID(id string) int {
	raw, err := os.ReadFile(filepath.Join(e.museDataDir(), "runtime", "muse", "sessions", id+".json"))
	if err != nil {
		return 0
	}
	var reg struct {
		ProcessGenerationHint string `json:"process_generation_hint"`
	}
	if json.Unmarshal(raw, &reg) != nil {
		return 0
	}
	var pid int
	if _, err := fmt.Sscanf(reg.ProcessGenerationHint, "pid=%d", &pid); err != nil {
		return 0
	}
	return pid
}

// isMuseProcess reports whether a command line runs Muse Code: the launcher
// `muse` or its binary `muse-bin-<version>`.
func isMuseProcess(command string) bool {
	base := commandBase(command)
	return base == "muse" || strings.HasPrefix(base, "muse-bin")
}

func (museProvider) Discover(ctx context.Context, env *Env) ([]Session, error) {
	bin := env.Bin("muse")
	if _, err := exec.LookPath(bin); err != nil && bin == "muse" {
		return nil, nil // Muse Code is not installed here
	}
	// MUSE_NO_AUTO_UPDATE keeps the listing from updating Muse Code.
	var raw []byte
	var err error
	if env.RunEnv != nil {
		raw, err = env.RunEnv(ctx, []string{"MUSE_NO_AUTO_UPDATE=1"}, nil, bin, "sessions", "--json")
	} else {
		raw, err = env.Run(ctx, nil, bin, "sessions", "--json")
	}
	if err != nil {
		return nil, fmt.Errorf("muse sessions: %w", err)
	}
	var listed struct {
		Sessions []museListed `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		return nil, fmt.Errorf("muse sessions: unexpected output: %s", oneLine(string(raw), 200))
	}
	procs, _ := env.Procs(ctx)
	var sessions []Session
	for _, l := range listed.Sessions {
		if l.SessionID == "" {
			continue
		}
		s := Session{Agent: Muse, NativeID: l.SessionID, Name: l.Name, Status: StatusIdle, Delivery: "unavailable (not in a tmux, herdr, or rex pane)"}
		s.Transcript = env.museTranscript(l.SessionID)
		if s.Transcript != "" {
			rows, _ := readJSONLTail(s.Transcript, tailBytes)
			info := museInspect(rows)
			s.Cwd, s.Title, s.Status = info.cwd, info.title, info.status
			s.UpdatedAt = modTime(s.Transcript)
			if !info.started.IsZero() {
				s.StartedAt = info.started
			}
		}
		// The registry's PID is only a hint: a PID is reused once its process
		// exits, so it counts only while a Muse process still holds it.
		if pid := env.museRegistryPID(l.SessionID); pid > 0 {
			if p, ok := procs[pid]; ok && isMuseProcess(p.Command) {
				s.PID = pid
				s.TTY = p.TTY
				if s.StartedAt.IsZero() {
					s.StartedAt = p.Start
				}
			}
		}
		if s.PID > 0 {
			if loc, ok := locate(ctx, env, s.PID, s.TTY); ok {
				s.Location = &loc
				s.Delivery = loc.describe()
			}
		}
		s.ID = MakeID(Muse, s.NativeID)
		sessions = append(sessions, s)
	}
	return sessions, nil
}

// museRecords returns the transcript records in a rows list. A record written
// as part of a transaction frame is stored as a JSON string under children.
func museRecords(rows []map[string]any) []map[string]any {
	var out []map[string]any
	for _, row := range rows {
		children, ok := row["children"].([]any)
		if !ok {
			out = append(out, row)
			continue
		}
		for _, c := range children {
			child, _ := c.(map[string]any)
			var rec map[string]any
			if json.Unmarshal([]byte(str(child, "record_json")), &rec) == nil {
				out = append(out, rec)
			}
		}
	}
	return out
}

// museTime reads a record's recorded_at, which Muse writes in microseconds.
func museTime(rec map[string]any) time.Time {
	us := num(rec, "recorded_at")
	if us <= 0 {
		return time.Time{}
	}
	return time.UnixMicro(int64(us))
}

// museInfo is what a transcript says about its session.
type museInfo struct {
	cwd     string
	title   string
	status  string
	started time.Time
}

// museInspect reads the working directory, first prompt, status, and start
// time of a session from its transcript rows. A run that has started and not
// yet reached a terminal event is working.
func museInspect(rows []map[string]any) museInfo {
	info := museInfo{status: StatusIdle}
	for _, rec := range museRecords(rows) {
		switch str(rec, "payload_type") {
		case "runtime.session.metadata":
			if info.cwd == "" {
				info.cwd = str(obj(rec, "payload"), "record", "workspace_root")
			}
		case "runtime.session":
			p := obj(rec, "payload")
			if str(p, "kind") != "run" {
				continue
			}
			ev := obj(p, "event")
			switch str(ev, "kind") {
			case "started":
				if info.title == "" {
					info.title = oneLine(str(ev, "prompt"), 200)
				}
				if info.started.IsZero() {
					info.started = museTime(rec)
				}
				info.status = StatusWorking
			case "terminal":
				info.status = StatusIdle
			}
		}
	}
	return info
}

func (museProvider) Transcript(_ context.Context, _ *Env, s Session) ([]Message, error) {
	if s.Transcript == "" {
		return nil, nil
	}
	rows, err := readJSONLTail(s.Transcript, tailBytes)
	if err != nil {
		return nil, err
	}
	var msgs []Message
	pending := map[string]int{}
	for _, rec := range museRecords(rows) {
		if str(rec, "payload_type") != "runtime.session" {
			continue
		}
		p := obj(rec, "payload")
		if str(p, "kind") != "run" {
			continue
		}
		ev := obj(p, "event")
		t := museTime(rec)
		switch str(ev, "kind") {
		case "started":
			msgs = appendMessage(msgs, "user", str(ev, "prompt"), t)
		case "assistant_message_committed":
			msgs = appendMessage(msgs, "assistant", str(ev, "text"), t)
		case "assistant_tool_calls_committed":
			calls, _ := ev["tool_calls"].([]any)
			for _, c := range calls {
				call, _ := c.(map[string]any)
				id := firstNonEmpty(str(call, "call_id"), str(call, "id"))
				msgs = appendTool(msgs, pending, id, newTool(str(call, "name"), str(call, "args")), t)
			}
		case "tool_result_batch_committed":
			results, _ := ev["results"].([]any)
			for _, r := range results {
				res, _ := r.(map[string]any)
				output, failed := museToolOutput(str(res, "text"))
				attachResult(msgs, pending, str(res, "tool_call_id"), output, failed)
			}
		}
	}
	return msgs, nil
}

// museToolOutput returns the output of a shell tool result, which Muse stores
// as a JSON object with output and exit_code, and whether it failed. Other
// results are returned as they are.
func museToolOutput(text string) (string, bool) {
	var res struct {
		Output   *string `json:"output"`
		ExitCode *int    `json:"exit_code"`
	}
	if json.Unmarshal([]byte(text), &res) != nil || res.Output == nil {
		return text, false
	}
	return *res.Output, res.ExitCode != nil && *res.ExitCode != 0
}

func (museProvider) Send(ctx context.Context, env *Env, s Session, text string, _ SendOptions) error {
	if s.Location == nil {
		return fmt.Errorf("muse session %s is not in a tmux, herdr, or rex pane; Muse takes messages only from its own terminal", s.ID)
	}
	m, err := muxFor(s.Location.Mux)
	if err != nil {
		return err
	}
	return m.submit(ctx, env, *s.Location, text)
}
