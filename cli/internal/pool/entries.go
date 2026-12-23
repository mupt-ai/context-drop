package pool

import (
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// FromSession describes a local session as an org agent on machine.
func FromSession(machine string, s agents.Session) Agent {
	a := Agent{Group: s.Group,
		ID:         machine + "/" + s.ID,
		Machine:    machine,
		Kind:       s.Agent,
		Role:       RoleMain,
		Status:     s.Status,
		Cwd:        s.Cwd,
		Name:       firstNonEmpty(s.Name, s.Title),
		StartedAt:  stamp(s.StartedAt),
		LastActive: stamp(s.UpdatedAt),
	}
	if s.Subagent {
		a.Role = RoleSubagent
		a.Root = machine + "/" + s.ParentID
		a.Parent = a.Root
		a.AgentType = s.Title
		a.Name = s.Name
	}
	switch {
	case s.Location != nil && s.Location.Mux != "":
		l := s.Location
		a.Location = &Location{Mux: l.Mux, Session: named(l.Session, ""), Window: named(l.Window, ""), Pane: named(l.Pane, l.Label)}
		a.LocationLabel = l.String()
	case s.App != "":
		a.Location = &Location{App: strings.TrimSuffix(s.App, "-desktop")}
		a.LocationLabel = agents.AppLabel(s.App)
	case s.TTY != "":
		a.Location = &Location{Terminal: true}
	}
	return a
}

func named(id, label string) *Named {
	if id == "" {
		return nil
	}
	return &Named{ID: id, Label: label}
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// FromMessages turns a transcript into entries.
func FromMessages(msgs []agents.Message) []Entry {
	entries := make([]Entry, 0, len(msgs))
	for _, m := range msgs {
		e := Entry{Text: m.Text, Time: stamp(m.Time)}
		switch m.Role {
		case "user", "assistant", "recap", "error":
			e.Type = m.Role
		case "tool":
			if m.Tool == nil {
				continue
			}
			e = Entry{Type: "tool", Time: e.Time, Name: m.Tool.Name, Input: m.Tool.Input, Result: m.Tool.Result, Failed: m.Tool.Failed}
		case "compacted":
			e = Entry{Type: "compacted", Trigger: m.Trigger, Summary: m.Text, Time: e.Time}
		case "system":
			continue
		default:
			e.Type = "assistant"
		}
		entries = append(entries, e)
	}
	return entries
}

// Narrow applies read options to a whole transcript: the current context run
// unless All, then only entries after the cursor, then the last N messages
// with the tool calls among and after them.
func Narrow(agent Agent, entries []Entry, opts ReadOptions) ReadResult {
	starts := []int{0}
	for i, e := range entries {
		if e.Type == "compacted" && i > 0 {
			starts = append(starts, i)
		}
	}
	res := ReadResult{Agent: agent, Runs: len(starts), Run: len(starts)}
	if !opts.All {
		entries = entries[starts[len(starts)-1]:]
	} else {
		res.Run = 1
	}
	if len(entries) > 0 {
		res.Cursor = entries[len(entries)-1].Time
	}
	if opts.After != "" {
		after, err := time.Parse(time.RFC3339Nano, opts.After)
		var kept []Entry
		for _, e := range entries {
			t, terr := time.Parse(time.RFC3339Nano, e.Time)
			if err != nil || terr != nil || t.After(after) {
				kept = append(kept, e)
			}
		}
		entries = kept
	}
	entries = agents.KeepLast(entries, opts.Last, func(e Entry) bool { return e.Type != "tool" && e.Type != "compacted" })
	if opts.Tools > 0 {
		entries = CollapseTools(entries, opts.Tools)
	}
	if entries == nil {
		entries = []Entry{}
	}
	res.Entries = entries
	if res.Cursor == "" {
		res.Cursor = opts.After
	}
	return res
}

// ToolsShown is how many of a run of tool calls a reader is shown: what the agent is doing now, without
// the hundreds of calls a busy agent makes between two messages.
const ToolsShown = 4

// CollapseTools keeps the last keep calls of each run of tool calls and counts the rest in the first kept
// call's Earlier, with the run's start in its Since. Collapsing an already collapsed list changes nothing.
func CollapseTools(entries []Entry, keep int) []Entry {
	out := make([]Entry, 0, len(entries))
	for i := 0; i < len(entries); {
		if entries[i].Type != "tool" {
			out = append(out, entries[i])
			i++
			continue
		}
		j := i
		for j < len(entries) && entries[j].Type == "tool" {
			j++
		}
		run := entries[i:j]
		if hidden := len(run) - keep; hidden > 0 {
			earlier, since := hidden+run[0].Earlier, firstNonEmpty(run[0].Since, run[0].Time)
			run = append([]Entry(nil), run[hidden:]...)
			run[0].Earlier, run[0].Since = run[0].Earlier+earlier, since
		}
		out = append(out, run...)
		i = j
	}
	return out
}
