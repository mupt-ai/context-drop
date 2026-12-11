package linear

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// The most-used Linear operations, shaped like Linear's own MCP tools: names, not IDs, in and out.
// Everything else goes through the GraphQL passthrough (APIRequest).

// IssueInfo is an issue as the tools show it.
type IssueInfo struct {
	Identifier  string    `json:"identifier"`
	Title       string    `json:"title"`
	URL         string    `json:"url"`
	State       string    `json:"state,omitempty"`
	Assignee    string    `json:"assignee,omitempty"`
	Team        string    `json:"team,omitempty"`
	Project     string    `json:"project,omitempty"`
	Priority    string    `json:"priority,omitempty"`
	Labels      []string  `json:"labels,omitempty"`
	Parent      string    `json:"parent,omitempty"`
	Description string    `json:"description,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`

	id, teamID string
}

type rawIssue struct {
	ID            string
	Identifier    string
	Title         string
	URL           string
	PriorityLabel string
	Description   string
	UpdatedAt     time.Time
	State         *struct{ Name string }
	Assignee      *struct{ Name string }
	Team          *struct{ ID, Key string }
	Project       *struct{ Name string }
	Parent        *struct{ Identifier string }
	Labels        struct{ Nodes []struct{ Name string } }
}

func (r rawIssue) info() IssueInfo {
	in := IssueInfo{Identifier: r.Identifier, Title: r.Title, URL: r.URL, Description: r.Description, UpdatedAt: r.UpdatedAt, id: r.ID}
	if r.PriorityLabel != "" && r.PriorityLabel != "No priority" {
		in.Priority = r.PriorityLabel
	}
	if r.State != nil {
		in.State = r.State.Name
	}
	if r.Assignee != nil {
		in.Assignee = r.Assignee.Name
	}
	if r.Team != nil {
		in.Team, in.teamID = r.Team.Key, r.Team.ID
	}
	if r.Project != nil {
		in.Project = r.Project.Name
	}
	if r.Parent != nil {
		in.Parent = r.Parent.Identifier
	}
	for _, l := range r.Labels.Nodes {
		in.Labels = append(in.Labels, l.Name)
	}
	return in
}

const issueFields = `id identifier title url priorityLabel updatedAt state { name } assignee { name } team { id key } project { name } labels { nodes { name } }`

// IssueFilter picks issues by name: a team's key or name, "me" or a person, a state's name or type,
// a label, a project, and words in the title or description.
type IssueFilter struct {
	Query    string `json:"query,omitempty"`
	Team     string `json:"team,omitempty"`
	Assignee string `json:"assignee,omitempty"`
	State    string `json:"state,omitempty"`
	Label    string `json:"label,omitempty"`
	Project  string `json:"project,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

func eqi(v string) map[string]any { return map[string]any{"eqIgnoreCase": v} }

func (f IssueFilter) graphql() map[string]any {
	m := map[string]any{}
	if f.Query != "" {
		c := map[string]any{"containsIgnoreCase": f.Query}
		m["or"] = []any{map[string]any{"title": c}, map[string]any{"description": c}}
	}
	if f.Team != "" {
		m["team"] = map[string]any{"or": []any{map[string]any{"key": eqi(f.Team)}, map[string]any{"name": eqi(f.Team)}}}
	}
	switch {
	case strings.EqualFold(f.Assignee, "me"):
		m["assignee"] = map[string]any{"isMe": map[string]any{"eq": true}}
	case strings.EqualFold(f.Assignee, "none"):
		m["assignee"] = map[string]any{"null": true}
	case f.Assignee != "":
		m["assignee"] = map[string]any{"or": []any{map[string]any{"name": eqi(f.Assignee)}, map[string]any{"displayName": eqi(f.Assignee)}, map[string]any{"email": eqi(f.Assignee)}}}
	}
	if f.State != "" { // a state's name ("In Progress") or its type (started, completed, ...)
		m["state"] = map[string]any{"or": []any{map[string]any{"name": eqi(f.State)}, map[string]any{"type": map[string]any{"eq": strings.ToLower(f.State)}}}}
	}
	if f.Label != "" {
		m["labels"] = map[string]any{"some": map[string]any{"name": eqi(f.Label)}}
	}
	if f.Project != "" {
		m["project"] = map[string]any{"name": eqi(f.Project)}
	}
	return m
}

// ListIssues returns the issues that match, latest change first.
func (c Client) ListIssues(ctx context.Context, f IssueFilter) ([]IssueInfo, error) {
	n := f.Limit
	if n <= 0 {
		n = 25
	}
	n = min(n, 100)
	var out struct{ Issues struct{ Nodes []rawIssue } }
	err := c.Do(ctx, `query($filter: IssueFilter, $n: Int!) { issues(filter: $filter, first: $n, orderBy: updatedAt) { nodes { `+issueFields+` } } }`,
		map[string]any{"filter": f.graphql(), "n": n}, &out)
	if err != nil {
		return nil, err
	}
	list := make([]IssueInfo, 0, len(out.Issues.Nodes))
	for _, r := range out.Issues.Nodes {
		list = append(list, r.info())
	}
	return list, nil
}

// Details returns one issue (ENG-123) with its description and parent.
func (c Client) Details(ctx context.Context, id string) (IssueInfo, error) {
	var out struct{ Issue *rawIssue }
	err := c.Do(ctx, `query($id: String!) { issue(id: $id) { `+issueFields+` description parent { identifier } } }`, map[string]any{"id": id}, &out)
	if err != nil {
		return IssueInfo{}, err
	}
	if out.Issue == nil {
		return IssueInfo{}, &Error{Message: "no issue " + id}
	}
	return out.Issue.info(), nil
}

// Team is a team and its workflow states.
type Team struct {
	Key    string   `json:"key"`
	Name   string   `json:"name"`
	States []string `json:"states"`
}

// Teams lists the workspace's teams with their state names.
func (c Client) Teams(ctx context.Context) ([]Team, error) {
	var out struct {
		Teams struct {
			Nodes []struct {
				Key, Name string
				States    struct{ Nodes []struct{ Name string } }
			}
		}
	}
	if err := c.Do(ctx, `query { teams(first: 100) { nodes { key name states { nodes { name } } } } }`, nil, &out); err != nil {
		return nil, err
	}
	list := make([]Team, 0, len(out.Teams.Nodes))
	for _, t := range out.Teams.Nodes {
		tm := Team{Key: t.Key, Name: t.Name, States: []string{}}
		for _, s := range t.States.Nodes {
			tm.States = append(tm.States, s.Name)
		}
		list = append(list, tm)
	}
	return list, nil
}

// IssueInput is what an issue is made or changed with. A nil field is left alone. Assignee takes "me"
// or a person's name or email, and "none" to unassign; Project takes "none" to clear it; Labels
// replaces the issue's labels; Priority is 0 none, 1 urgent, 2 high, 3 medium, 4 low.
type IssueInput struct {
	Team        string    `json:"team,omitempty"`
	Title       *string   `json:"title,omitempty"`
	Description *string   `json:"description,omitempty"`
	Assignee    *string   `json:"assignee,omitempty"`
	State       *string   `json:"state,omitempty"`
	Labels      *[]string `json:"labels,omitempty"`
	Project     *string   `json:"project,omitempty"`
	Priority    *int      `json:"priority,omitempty"`
	Parent      string    `json:"parent,omitempty"`
}

// UpdateRequest changes an issue.
type UpdateRequest struct {
	ID string `json:"id"`
	IssueInput
}

// IDRequest names one issue.
type IDRequest struct {
	ID string `json:"id"`
}

// CreateIssue makes an issue in a team.
func (c Client) CreateIssue(ctx context.Context, in IssueInput) (IssueInfo, error) {
	if in.Team == "" || in.Title == nil || strings.TrimSpace(*in.Title) == "" {
		return IssueInfo{}, &Error{Message: "give a team and a title"}
	}
	teamID, err := c.lookup(ctx, "team", in.Team, "teams", "TeamFilter", "key name", anyOf("key", "name", in.Team), nil)
	if err != nil {
		return IssueInfo{}, err
	}
	input, err := c.issueInput(ctx, teamID, in)
	if err != nil {
		return IssueInfo{}, err
	}
	input["teamId"] = teamID
	var out struct{ IssueCreate struct{ Issue *rawIssue } }
	err = c.Do(ctx, `mutation($input: IssueCreateInput!) { issueCreate(input: $input) { success issue { `+issueFields+` } } }`, map[string]any{"input": input}, &out)
	if err != nil {
		return IssueInfo{}, err
	}
	if out.IssueCreate.Issue == nil {
		return IssueInfo{}, &Error{Message: "the issue was not created"}
	}
	return out.IssueCreate.Issue.info(), nil
}

// UpdateIssue changes an issue.
func (c Client) UpdateIssue(ctx context.Context, req UpdateRequest) (IssueInfo, error) {
	cur, err := c.Details(ctx, req.ID)
	if err != nil {
		return IssueInfo{}, err
	}
	input, err := c.issueInput(ctx, cur.teamID, req.IssueInput)
	if err != nil {
		return IssueInfo{}, err
	}
	if len(input) == 0 {
		return IssueInfo{}, &Error{Message: "nothing to change"}
	}
	var out struct{ IssueUpdate struct{ Issue *rawIssue } }
	err = c.Do(ctx, `mutation($id: String!, $input: IssueUpdateInput!) { issueUpdate(id: $id, input: $input) { success issue { `+issueFields+` } } }`,
		map[string]any{"id": cur.id, "input": input}, &out)
	if err != nil {
		return IssueInfo{}, err
	}
	if out.IssueUpdate.Issue == nil {
		return IssueInfo{}, &Error{Message: "the issue was not updated"}
	}
	return out.IssueUpdate.Issue.info(), nil
}

// issueInput turns names into the IDs Linear wants.
func (c Client) issueInput(ctx context.Context, teamID string, in IssueInput) (map[string]any, error) {
	m := map[string]any{}
	if in.Title != nil {
		m["title"] = *in.Title
	}
	if in.Description != nil {
		m["description"] = *in.Description
	}
	if in.Priority != nil {
		if *in.Priority < 0 || *in.Priority > 4 {
			return nil, &Error{Message: "priority is 0 (none), 1 (urgent), 2 (high), 3 (medium) or 4 (low)"}
		}
		m["priority"] = *in.Priority
	}
	if in.Assignee != nil {
		if strings.EqualFold(*in.Assignee, "none") {
			m["assigneeId"] = nil
		} else if strings.EqualFold(*in.Assignee, "me") {
			var out struct{ Viewer struct{ ID string } }
			if err := c.Do(ctx, `query { viewer { id } }`, nil, &out); err != nil {
				return nil, err
			}
			m["assigneeId"] = out.Viewer.ID
		} else {
			id, err := c.lookup(ctx, "person", *in.Assignee, "users", "UserFilter", "name displayName email", anyOf("name", "displayName", "email", *in.Assignee), nil)
			if err != nil {
				return nil, err
			}
			m["assigneeId"] = id
		}
	}
	if in.State != nil {
		id, err := c.lookup(ctx, "state", *in.State, "workflowStates", "WorkflowStateFilter", "name", map[string]any{"name": eqi(*in.State)}, map[string]any{"team": idIs(teamID)})
		if err != nil {
			return nil, err
		}
		m["stateId"] = id
	}
	if in.Labels != nil {
		ids := []string{}
		for _, l := range *in.Labels {
			id, err := c.lookup(ctx, "label", l, "issueLabels", "IssueLabelFilter", "name", map[string]any{"name": eqi(l)},
				map[string]any{"or": []any{map[string]any{"team": idIs(teamID)}, map[string]any{"team": map[string]any{"null": true}}}})
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		m["labelIds"] = ids
	}
	if in.Project != nil {
		if strings.EqualFold(*in.Project, "none") {
			m["projectId"] = nil
		} else {
			id, err := c.lookup(ctx, "project", *in.Project, "projects", "ProjectFilter", "name", map[string]any{"name": eqi(*in.Project)}, nil)
			if err != nil {
				return nil, err
			}
			m["projectId"] = id
		}
	}
	if in.Parent != "" {
		p, err := c.Issue(ctx, strings.TrimPrefix(in.Parent, Prefix))
		if err != nil {
			return nil, err
		}
		m["parentId"] = p.ID
	}
	return m, nil
}

func idIs(id string) map[string]any { return map[string]any{"id": map[string]any{"eq": id}} }

// anyOf matches records where any of the fields equals want, in any case.
func anyOf(fields ...string) map[string]any {
	want := fields[len(fields)-1]
	var or []any
	for _, f := range fields[:len(fields)-1] {
		or = append(or, map[string]any{f: eqi(want)})
	}
	return map[string]any{"or": or}
}

// lookup finds the ID of the one record of a kind (root, like "users", whose filter type is ftype and
// which has these fields) that match names, within scope. Linear does the matching, so a big
// workspace is no different from a small one. More than one match is an error, not a guess; none
// lists some of what there is.
func (c Client) lookup(ctx context.Context, kind, want, root, ftype, fields string, match, scope map[string]any) (string, error) {
	filter := map[string]any{}
	for k, v := range scope {
		filter[k] = v
	}
	for k, v := range match {
		filter[k] = v
	}
	type node struct{ ID, Name, Key string }
	query := fmt.Sprintf(`query($f: %s) { %s(first: 10, filter: $f) { nodes { id %s } } }`, ftype, root, fields)
	var out map[string]struct{ Nodes []node }
	if err := c.Do(ctx, query, map[string]any{"f": filter}, &out); err != nil {
		return "", err
	}
	nodes := out[root].Nodes
	if len(nodes) == 1 {
		return nodes[0].ID, nil
	}
	if len(nodes) > 1 {
		return "", &Error{Message: fmt.Sprintf("more than one %s is called %q; use linear_api with the ID", kind, want)}
	}
	var some struct{ Nodes []node }
	var sample map[string]struct{ Nodes []node }
	var have []string
	if err := c.Do(ctx, fmt.Sprintf(`query($f: %s) { %s(first: 25, filter: $f) { nodes { id %s } } }`, ftype, root, fields), map[string]any{"f": scope}, &sample); err == nil {
		some = sample[root]
		for _, n := range some.Nodes {
			have = append(have, cmpName(n.Key, n.Name))
		}
	}
	return "", &Error{Message: fmt.Sprintf("no %s %q (have: %s)", kind, want, strings.Join(have, ", "))}
}

func cmpName(key, name string) string {
	if key != "" {
		return key
	}
	return name
}
