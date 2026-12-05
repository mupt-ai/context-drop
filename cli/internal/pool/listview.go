package pool

import (
	"sort"
	"strings"

	"contextdrop.dev/context-drop/internal/agents"
)

// ListCap is the most agents `cdrop list` prints. Past it, a search or a filter narrows the list first.
const ListCap = 1000

// View is how `cdrop list` picks its rows: busy agents, blocked ones first, and idle (or offline) ones
// only with All; with a Search, only the agents that have every one of its words.
type View struct {
	All    bool     `json:"all,omitempty"`
	Search []string `json:"search,omitempty"`
}

// Row is what a View reads of one listed agent.
type Row struct {
	ID, Status string
	// Root is the main session a subagent runs in; empty for a main session.
	Root string
	// Text is what a search looks in.
	Text []string
}

// AgentRow is an org agent as a View reads it.
func AgentRow(a Agent) Row {
	r := Row{ID: a.ID, Status: a.Status, Text: []string{a.ID, a.Machine, a.Kind, a.AgentType, a.Name, a.Cwd, a.LocationLabel}}
	if a.Role != RoleMain {
		r.Root = a.Root
		if r.Root == "" {
			r.Root = a.Parent
		}
	}
	return r
}

// rank orders statuses: blocked first, then the working (and unknown), then idle and offline.
func rank(status string) int {
	switch status {
	case agents.StatusBlocked:
		return 0
	case agents.StatusIdle, StatusOffline:
		return 2
	}
	return 1
}

// Matches reports whether every word of the search is in the row, ignoring case.
func (v View) Matches(r Row) bool {
	if len(v.Search) == 0 {
		return true
	}
	text := strings.ToLower(strings.Join(r.Text, "\x00"))
	for _, word := range v.Search {
		if !strings.Contains(text, strings.ToLower(word)) {
			return false
		}
	}
	return true
}

// Arrange keeps the rows the view shows, in its order, and counts the idle and offline ones it leaves
// out. A main session moves with its subagents: it stays when any of them is busy, and they are listed
// under it. Within each rank the order given holds.
func Arrange[T any](v View, rows []T, describe func(T) Row) (kept []T, hidden int) {
	type member struct {
		row T
		// rank is the row's own; a main session's is -1, so it shows with its group.
		rank int
	}
	type group struct {
		rank    int
		members []member
	}
	var groups []*group
	byRoot := map[string]*group{}
	for _, row := range rows {
		r := describe(row)
		if !v.Matches(r) {
			continue
		}
		key := r.Root
		if key == "" {
			key = r.ID
		}
		g := byRoot[key]
		if g == nil {
			g = &group{rank: 2}
			byRoot[key] = g
			groups = append(groups, g)
		}
		own := rank(r.Status)
		g.rank = min(g.rank, own)
		if r.Root == "" {
			own = -1
		}
		g.members = append(g.members, member{row, own})
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].rank < groups[j].rank })
	for _, g := range groups {
		// The main session leads its group, wherever its subagents were given.
		sort.SliceStable(g.members, func(i, j int) bool { return g.members[i].rank == -1 && g.members[j].rank != -1 })
		for _, m := range g.members {
			if v.All || g.rank < 2 && m.rank < 2 {
				kept = append(kept, m.row)
			} else {
				hidden++
			}
		}
	}
	return kept, hidden
}

// ListQuery asks the server for the agents `cdrop list` shows.
type ListQuery struct {
	Selector Selector `json:"selector"`
	View     View     `json:"view"`
	// TopLevel leaves out subagents.
	TopLevel bool `json:"top_level,omitempty"`
	// Limit is the most agents the page holds; past it, the page holds none and says how many match.
	Limit int `json:"limit,omitempty"`
}

// ListPage is the server's answer to a ListQuery. The asking machine's own agents are in it whatever
// their status, and count in neither number: it sees what runs on it for itself, and lists them by that.
type ListPage struct {
	Agents []Agent `json:"agents"`
	// Matched is how many of the other machines' agents the view keeps; Hidden how many it leaves out.
	Matched int `json:"matched"`
	Hidden  int `json:"hidden"`
}

// Page picks a ListQuery's agents out of the org's, in the order given, for the machine named here.
func (q ListQuery) Page(list []Agent, here string) ListPage {
	selected := func(a Agent) bool { return q.Selector.Matches(a) && (!q.TopLevel || a.Role == RoleMain) }
	mine := func(a Agent) bool { return here != "" && a.Machine == here }
	var others []Agent
	for _, a := range list {
		if selected(a) && !mine(a) {
			others = append(others, a)
		}
	}
	kept, hidden := Arrange(q.View, others, AgentRow)
	page := ListPage{Agents: []Agent{}, Matched: len(kept), Hidden: hidden}
	if q.Limit > 0 && len(kept) > q.Limit {
		return page
	}
	keep := make(map[string]bool, len(kept))
	for _, a := range kept {
		keep[a.ID] = true
	}
	for _, a := range list {
		if selected(a) && (keep[a.ID] || mine(a) && q.View.Matches(AgentRow(a))) {
			page.Agents = append(page.Agents, a)
		}
	}
	return page
}
