package orgserver

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/services/server/corehost"
)

// What the org's tools say of machines, agents and messages, for the hire that calls them.

// since says how long ago an agent last did anything.
func since(lastActive string) string {
	t, err := time.Parse(time.RFC3339Nano, lastActive)
	if err != nil {
		return ""
	}
	switch d := time.Since(t); {
	case d < time.Minute:
		return "active now"
	case d < time.Hour:
		return fmt.Sprintf("active %dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("active %dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("active %dd ago", int(d.Hours()/24))
	}
}

func (s *Server) listMachines(ctx context.Context, c Caller) string {
	machines := s.AgentMachines(ctx, c, false)
	if len(machines) == 0 {
		return "You were not given any machines."
	}
	active := make(map[string]int, len(machines))
	for _, m := range machines {
		if m.Online && m.Given {
			active[m.Name] = 0
		}
	}
	if len(active) > 0 {
		// Like members, use only the agents reported by the machines (already filtered
		// by sharing on the daemon), and only on machines this caller can read.
		for _, a := range s.agents(c.Org) {
			if _, ok := active[a.Machine]; ok && a.Role == agentapi.RoleMain && a.Status != agentapi.StatusOffline {
				active[a.Machine]++
			}
		}
	}
	var b strings.Builder
	for _, m := range machines {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		about := []string{}
		if owner := ownedBy(m, c.Requester); owner != "" {
			about = append(about, owner)
		}
		if m.Online {
			about = append(about, "online")
		} else {
			about = append(about, "offline")
		}
		if m.Lets {
			about = append(about, "lets you start agents")
		} else {
			about = append(about, "does not let you start agents")
		}
		if n := active[m.Name]; n == 1 {
			about = append(about, "1 active agent")
		} else {
			about = append(about, fmt.Sprintf("%d active agents", n))
		}
		b.WriteString(m.Name + ": " + strings.Join(about, ", "))
		if !m.Online || !m.Lets {
			continue
		}
		switch {
		case m.Folders == nil:
			b.WriteString("\n  Start folders unknown.")
		case len(m.Folders) == 0:
			b.WriteString("\n  No start folders.")
		default:
			details := make(map[string]agentapi.FolderInfo, len(m.FolderDetails))
			for _, folder := range m.FolderDetails {
				details[folder.Path] = folder
			}
			for _, path := range m.Folders {
				fmt.Fprintf(&b, "\n  %s", startFolderText(path, details))
			}
		}
	}
	return b.String()
}

// ownedBy says whose a machine is, for list_machines, and whether that is who the hire's turn
// is for: a start there needs nobody's approval, where on another person's machine it needs theirs.
func ownedBy(m corehost.AgentMachine, requester string) string {
	switch {
	case m.AddedByID == "":
		return ""
	case m.AddedByID == requester:
		return "owned by " + cmp.Or(m.AddedBy, "someone") + ", who you are working for now"
	}
	return "owned by " + cmp.Or(m.AddedBy, "someone")
}

func startFolderText(path string, details map[string]agentapi.FolderInfo) string {
	if path == "/" {
		return "Anywhere (/)"
	}
	folder, checked := details[path]
	if strings.ContainsFunc(path, unicode.IsControl) {
		path = strconv.Quote(path)
	}
	switch {
	case !checked:
		return path // the machine was too busy to look
	case !folder.Exists:
		return path + " (missing on disk)"
	case folder.Repo != "":
		return path + "  " + folder.Repo
	case folder.NoOrigin:
		return path + " (no origin repo)"
	default:
		return path
	}
}

// listAgents says what is running in an org, a line for each agent, the most recently active first
// and each main agent followed by the agents it started. Only agents on machines reads admits are
// listed.
func listAgents(org string, snapshot []agentapi.Agent, sel agentapi.Selector, reads func(machine string) bool, f fleet, owner func(agentapi.Agent) *agentapi.Owner) string {
	var lines []string
	type counts struct{ total, working, blocked int }
	var mains, subs counts
	for _, a := range snapshot {
		if !sel.Matches(a) || !reads(a.Machine) || (f.members != nil && !f.members[a.ID]) {
			continue
		}
		main := a.Role == agentapi.RoleMain
		group := &mains
		if !main {
			if !listed(a) {
				continue
			}
			group = &subs
		}
		group.total++
		switch a.Status {
		case agentapi.StatusWorking:
			group.working++
		case agentapi.StatusBlocked:
			group.blocked++
		}
		parts := []string{a.Address(), a.Kind, a.Status}
		for _, part := range []string{since(a.LastActive), a.Cwd, strings.Join(strings.Fields(cmp.Or(a.AgentType, a.Name)), " ")} {
			if part != "" {
				parts = append(parts, part)
			}
		}
		row := agentapi.Listed{Agent: a, StartedBy: f.direct[a.ID], Owner: owner(a)}
		if row.Owner != nil {
			parts = append(parts, "owner "+row.Owner.Name+" ("+row.Owner.ID+")")
		}
		if label := row.StarterLabel(); label != "" {
			parts = append(parts, "started by "+label)
		}
		line := strings.Join(parts, " · ")
		if !main {
			line = "  └ " + line
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		if !sel.IsZero() || f.members != nil {
			return "No agent in " + org + " matches."
		}
		return "No agents are running in " + org + " right now."
	}
	summary, noun := mains, "agent"
	if mains.total == 0 {
		summary, noun = subs, "subagent"
	}
	if summary.total != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s in %s (%d working, %d blocked). Each line: ID · harness · status · last active · folder · name · owner (the person it belongs to, and their ID) · started by (when known).\n\n%s", summary.total, noun, org, summary.working, summary.blocked, strings.Join(lines, "\n"))
}

// transcript prints an agent's entries under a line that says which agent and what it
// is doing, and ends with the cursor for reading on. Only the end of a very long one is kept.
func transcript(res agentapi.ReadResult) string {
	var b strings.Builder
	agentapi.WriteEntries(&b, res.Entries, time.UTC)
	text := b.String()
	if r := []rune(text); len(r) > readMax {
		text = "… (the start was left out; ask for fewer messages with last)\n" + string(r[len(r)-readMax:])
	}
	a := res.Agent
	head := []string{a.ID, a.Kind}
	for _, part := range []string{a.Status, a.Cwd} {
		if part != "" && part != "unknown" {
			head = append(head, part)
		}
	}
	return fmt.Sprintf("%s\n\n%s\n(Times are UTC. cursor: %s; pass it as after to read only what is newer.)\n", strings.Join(head, " · "), text, res.Cursor)
}

// agentMessages says what the org's agents told each other: the latest, or the ones matching query.
// Only messages to or from an agent on a machine reads admits are told.
func (s *Server) agentMessages(org, query string, limit int, reads func(machine string) bool) (string, error) {
	if !s.keepsMessages() {
		return "", fmt.Errorf("this server keeps no messages between agents")
	}
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, maxFound)
	var msgs []Message
	var err error
	query = strings.TrimSpace(query)
	if query != "" {
		if msgs, err = s.store.Search(org, "", query, ""); err == nil {
			// A search comes back newest first, and as the part of each message around the match.
			slices.Reverse(msgs)
		}
	} else {
		msgs, _, _, err = s.store.Messages(org, "", "", messageWindow{limit: messagePage})
	}
	if err != nil {
		return "", fmt.Errorf("could not read the messages")
	}
	on := func(a Member) bool {
		machine, _, _ := strings.Cut(a.ID, "/")
		return reads(machine)
	}
	kept := msgs[:0]
	for _, m := range msgs {
		if on(m.From) || on(m.To) {
			kept = append(kept, m)
		}
	}
	msgs = kept
	if len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	if len(msgs) == 0 {
		if query != "" {
			return "No message between agents in " + org + " matches.", nil
		}
		return "The agents in " + org + " have not messaged each other lately.", nil
	}
	name := func(a Member) string {
		if a.Name != "" {
			return a.Name + " (" + a.ID + ")"
		}
		return a.ID
	}
	var b strings.Builder
	for i, m := range msgs {
		if i > 0 {
			b.WriteString("\n")
		}
		what := "message"
		if m.Kind == kindAsk {
			what = "question"
		}
		fmt.Fprintf(&b, "── %s · %s → %s · %s\n%s\n", time.UnixMilli(m.At).UTC().Format("Jan 2 15:04"), name(m.From), name(m.To), what, clip(m.Text, 2000))
		switch {
		case m.Error != nil:
			fmt.Fprintf(&b, "(not delivered: %s)\n", m.Error.Message)
		case m.Answer != "":
			fmt.Fprintf(&b, "answer: %s\n", clip(m.Answer, 2000))
		case m.Pending:
			b.WriteString("(being answered)\n")
		}
	}
	b.WriteString("\n(Times are UTC.)\n")
	return b.String(), nil
}
