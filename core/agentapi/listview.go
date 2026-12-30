package agentapi

import (
	"slices"
	"sort"
	"strings"
	"time"
)

// ListCap is the most agents `cdrop list` prints. Past it, a search or a filter narrows the list first.
const ListCap = 1000

// RecentWindow is how recently an idle agent was active for `cdrop list` to still show it.
const RecentWindow = time.Hour

// View is how `cdrop list` picks its rows: busy agents, blocked ones first, then idle ones that were active
// within RecentWindow, and the rest of the idle (and the offline) ones only with All; with a Search, only the agents that have every one of its words; with TopLevel, no
// subagents.
type View struct {
	All      bool     `json:"all,omitempty"`
	Search   []string `json:"search,omitempty"`
	TopLevel bool     `json:"top_level,omitempty"`
}

// Row is what a View reads of one listed agent.
type Row struct {
	ID, Status string
	// Active is when the agent last did anything; zero when unknown.
	Active time.Time
	// Root is the main session a subagent runs in; empty for a main session.
	Root string
	// Text is what a search looks in.
	Text []string
}

// AgentRow is an org agent as a View reads it.
func AgentRow(a Agent) Row {
	active, _ := time.Parse(time.RFC3339Nano, a.LastActive)
	r := Row{ID: a.ID, Status: a.Status, Active: active, Text: []string{a.ID, a.Machine, a.Kind, a.AgentType, a.Name, a.Cwd, a.LocationLabel}}
	if a.Role != RoleMain {
		r.Root = a.Root
		if r.Root == "" {
			r.Root = a.Parent
		}
	}
	return r
}

// rank orders rows: people and groups first, then the blocked, then the working (and unknown), then the idle that were active within
// RecentWindow of now, then the other idle and the offline. Rows ranked below 3 are the ones list shows.
func rank(r Row, now time.Time) int {
	switch r.Status {
	case "":
		return -1
	case StatusBlocked:
		return 0
	case StatusIdle:
		if !r.Active.IsZero() && now.Sub(r.Active) <= RecentWindow {
			return 2
		}
		return 3
	case StatusOffline:
		return 3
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

// Arrange keeps the rows the view shows, in its order, and counts the ones the search finds that it
// leaves out for being idle or offline. A main session and its subagents are one group, ranked by its
// busiest member whether the search or TopLevel shows that member or not: the main session leads the
// group and shows while any of it is busy or recently active, and a subagent shows only with All unless it
// is itself busy or recently active. Within each rank
// the order given holds.
func Arrange[T any](v View, rows []T, describe func(T) Row) (kept []T, hidden int) {
	type member struct {
		row T
		// rank is the row's own; a main session's is -1, so it shows with its group.
		rank         int
		found, under bool
	}
	type group struct {
		rank    int
		members []member
	}
	now := time.Now()
	var groups []*group
	byRoot := map[string]*group{}
	for _, row := range rows {
		r := describe(row)
		key := r.Root
		if key == "" {
			key = r.ID
		}
		g := byRoot[key]
		if g == nil {
			g = &group{rank: 3}
			byRoot[key] = g
			groups = append(groups, g)
		}
		own := rank(r, now)
		g.rank = min(g.rank, own)
		if r.Root == "" {
			own = -1
		}
		g.members = append(g.members, member{row: row, rank: own, found: v.Matches(r), under: r.Root != ""})
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].rank < groups[j].rank })
	for _, g := range groups {
		// The main session leads its group, wherever its subagents were given.
		sort.SliceStable(g.members, func(i, j int) bool { return g.members[i].rank == -1 && g.members[j].rank != -1 })
		for _, m := range g.members {
			switch {
			case !m.found || v.TopLevel && m.under:
			case v.All || g.rank < 3 && m.rank < 3:
				kept = append(kept, m.row)
			default:
				hidden++
			}
		}
	}
	return kept, hidden
}

// Listed is a member as `cdrop list` shows it on a machine in an org. A person's or a group's ID is the name they go
// by, and their Kind says which they are; a person's Name is their full name, and a group's says who is in it.
type Listed struct {
	Agent
	// HereOnly is set for a session on the listing machine that the org cannot reach: the machine does
	// not share it, or its daemon is not connected. Commands run on that machine reach it all the same.
	HereOnly bool `json:"here_only,omitempty"`
	// StartedBy is the direct starter recorded by the org: a full agent ID or a machine.
	StartedBy string `json:"started_by,omitempty"`
	// Owner is the person the agent belongs to, and a person themselves; nil when it is nobody's.
	Owner *Owner `json:"owner,omitempty"`
	// You is set for the person who added the machine that asked.
	You bool `json:"you,omitempty"`
}

// TypedAs is what people type for a listed member: a hire's name, or else its ID.
func (a Listed) TypedAs() string {
	if a.Kind == KindHire {
		return strings.TrimPrefix(a.Address(), AgentPrefix)
	}
	return a.ID
}

// StarterLabel is the address of the direct starter as shown in a list.
func (a Listed) StarterLabel() string {
	if IsHireID(a.StartedBy) {
		machine, _, _ := SplitID(a.StartedBy)
		return machine
	}
	return a.StartedBy
}

// WithHere is the org's agents that sel selects, with the sessions the machine named here found on
// itself (mine) among them: those the org does not have, and those it has as offline. The server knows
// only what each machine's daemon shares, and an agent works beside the rest of its machine's sessions
// whether the org sees them or not. What the org said of an agent (who started it, whose it is) stays with it.
func WithHere(org []Listed, sel Selector, here string, mine []Agent) []Listed {
	var list []Listed
	at := map[string]int{}
	for _, a := range org {
		if sel.Matches(a.Agent) {
			at[a.ID] = len(list)
			list = append(list, a)
		}
	}
	for _, a := range mine {
		if here == "" || a.Machine != here || !strings.HasPrefix(a.ID, here+"/") || !sel.Matches(a) {
			continue
		}
		if i, ok := at[a.ID]; !ok {
			list = append(list, Listed{Agent: a, HereOnly: true})
		} else if list[i].Status == StatusOffline {
			list[i] = Listed{Agent: a, HereOnly: true, StartedBy: list[i].StartedBy, Owner: list[i].Owner}
		}
	}
	return list
}

// Listing is agents as a list has them, hires among them, before the org says anything more of them.
func Listing(agents []Agent) []Listed {
	out := make([]Listed, len(agents))
	for i, a := range agents {
		if out[i] = (Listed{Agent: a}); a.Role == RoleMain && IsAgentMachine(a.Machine) {
			out[i].Kind = KindHire
		}
	}
	return out
}

// ListQuery asks for the agents `cdrop list` shows. The server answers it so that a large org sends
// only those.
type ListQuery struct {
	Selector  Selector `json:"selector"`
	StartedBy string   `json:"started_by,omitempty"`
	View      View     `json:"view"`
	// Here is what the asking machine found running on itself, which the org may not have.
	Here []Agent `json:"here,omitempty"`
	// Limit is the most agents the page holds; past it, the page holds none and says how many match.
	Limit int `json:"limit,omitempty"`
	// Statuses and Owner, when set, keep only agents in one of those statuses, and what is that person's, by
	// handle, ID, or me.
	Statuses []string `json:"statuses,omitempty"`
	Owner    string   `json:"owner,omitempty"`
}

// Keeps reports whether an agent is one of those the query's Statuses and Owner ask for.
func (q ListQuery) Keeps(a Listed) bool {
	return (len(q.Statuses) == 0 || slices.Contains(q.Statuses, a.Status)) &&
		(q.Owner == "" || a.Owner != nil && a.Owner.ID == q.Owner)
}

// ListPage is the answer to a ListQuery: the members to list, in order.
type ListPage struct {
	Members []Listed `json:"members"`
	// Matched is how many members the view keeps, Hidden how many it leaves out for being idle or offline.
	Matched int `json:"matched"`
	Hidden  int `json:"hidden"`
}

// Page arranges and caps rows after the org and the asking machine's results have been filtered.
func (q ListQuery) Page(list []Listed) ListPage {
	// Before the cap, so that a few of a large org's agents can always be asked for.
	list = slices.DeleteFunc(slices.Clone(list), func(a Listed) bool { return !q.Keeps(a) })
	kept, hidden := Arrange(q.View, list, func(a Listed) Row { return AgentRow(a.Agent) })
	page := ListPage{Members: []Listed{}, Matched: len(kept), Hidden: hidden}
	if q.Limit <= 0 || len(kept) <= q.Limit {
		page.Members = append(page.Members, kept...)
	}
	return page
}
