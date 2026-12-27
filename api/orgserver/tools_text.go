package orgserver

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/pool"
)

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

func (s *Server) listMachines(ctx context.Context, c Caller, reads func(string) bool) string {
	machines := s.agentMachines(ctx, c, reads)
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
		// Like list_agents, use only the agents reported by the machines (already filtered
		// by sharing on the daemon), and only on machines this caller can read.
		for _, a := range s.agents(c.Org) {
			if _, ok := active[a.Machine]; ok && a.Role == pool.RoleMain && a.Status != pool.StatusOffline {
				active[a.Machine]++
			}
		}
	}
	var b strings.Builder
	for _, m := range machines {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		status, lets, agents := "offline", "does not let you start agents", "active agents"
		if m.Online {
			status = "online"
		}
		if m.Lets {
			lets = "lets you start agents"
		}
		count := active[m.Name]
		if count == 1 {
			agents = "active agent"
		}
		fmt.Fprintf(&b, "%s: %s%s, %s, %d %s", m.Name, ownedBy(m, c.requester()), status, lets, count, agents)
		if !m.Online || !m.Lets {
			continue
		}
		switch {
		case m.Folders == nil:
			b.WriteString("\n  Start folders unknown.")
		case len(m.Folders) == 0:
			b.WriteString("\n  No start folders.")
		default:
			details := make(map[string]pool.FolderInfo, len(m.FolderDetails))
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
		return "owned by " + firstOf(m.AddedBy, "someone") + ", who you are working for now, "
	}
	return "owned by " + firstOf(m.AddedBy, "someone") + ", "
}

func startFolderText(path string, details map[string]pool.FolderInfo) string {
	if path == "/" {
		return "Anywhere (/)"
	}
	folder, checked := details[path]
	if strings.ContainsFunc(path, unicode.IsControl) {
		path = strconv.Quote(path)
	}
	switch {
	case !checked:
		return path // older daemons return only the path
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
// listed. It also returns the agents it listed.
func listAgents(org string, snapshot []pool.Agent, sel pool.Selector, reads func(machine string) bool, f fleet, owner func(pool.Agent) *pool.Owner) (string, []pool.Listed) {
	var lines []string
	shown := []pool.Listed{}
	type counts struct{ total, working, blocked int }
	var mains, subs counts
	for _, a := range snapshot {
		if !sel.Matches(a) || !reads(a.Machine) || (f.members != nil && !f.members[a.ID]) {
			continue
		}
		main := a.Role == pool.RoleMain
		group := &mains
		if !main {
			if !listed(a) {
				continue
			}
			group = &subs
		}
		group.total++
		switch a.Status {
		case agents.StatusWorking:
			group.working++
		case agents.StatusBlocked:
			group.blocked++
		}
		parts := []string{a.Address(), a.Kind, a.Status}
		for _, part := range []string{since(a.LastActive), a.Cwd, strings.Join(strings.Fields(firstOf(a.AgentType, a.Name)), " ")} {
			if part != "" {
				parts = append(parts, part)
			}
		}
		row := pool.Listed{Agent: a, StartedBy: f.direct[a.ID]}
		if owner != nil {
			row.Owner = owner(a)
		}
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
		shown = append(shown, row)
	}
	if len(lines) == 0 {
		if !sel.IsZero() || f.members != nil {
			return "No agent in " + org + " matches.", shown
		}
		return "No agents are running in " + org + " right now.", shown
	}
	summary, noun := mains, "agent"
	if mains.total == 0 {
		summary, noun = subs, "subagent"
	}
	if summary.total != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s in %s (%d working, %d blocked). Each line: ID · harness · status · last active · folder · name · owner (the person it belongs to, and their ID) · started by (when known).\n\n%s", summary.total, noun, org, summary.working, summary.blocked, strings.Join(lines, "\n")), shown
}

// transcript prints entries of an agent's transcript under a line that says which agent and what it
// is doing, and ends with the cursor for reading on. Only the end of a very long one is kept.
func transcript(res pool.ReadResult, entries []pool.Entry) string {
	var b strings.Builder
	pool.WriteEntries(&b, entries, time.UTC)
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
	if !s.keepsChat() {
		return "", fmt.Errorf("this server keeps no messages between agents")
	}
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, chatFound)
	var msgs []ChatMessage
	var err error
	if strings.TrimSpace(query) != "" {
		if msgs, err = s.store.SearchChat(org, query); err == nil {
			// A search comes back newest first, and as the part of each message around the match.
			for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
				msgs[i], msgs[j] = msgs[j], msgs[i]
			}
		}
	} else {
		msgs, _, _, err = s.store.ChatMessages(org, "", chatWindow{})
	}
	if err != nil {
		return "", fmt.Errorf("could not read the messages")
	}
	on := func(a ChatAgent) bool {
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
	name := func(a ChatAgent) string {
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
		if m.Kind == chatAsk {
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
