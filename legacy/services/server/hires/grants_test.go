package hires

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// A hire stored when it had a tool for each place it sent to reaches the same places and no others: its grants are
// renamed as it is read, once, and an extension from elsewhere that still has a tool of an old name keeps it denied.
func TestStoredGrantsKeepTheirReach(t *testing.T) {
	posts := []sdk.RegisteredTool{
		{Extension: "slack", Connected: true, Tool: sdk.ToolSpec{Name: "send_to_slack"}},
		{Extension: "linear", Connected: true, Tool: sdk.ToolSpec{Name: "send_to_linear"}},
		{Extension: "fax", Connected: true, Tool: sdk.ToolSpec{Name: "message_fax"}},
	}
	for name, tc := range map[string]struct {
		stored string
		sends  string
		others []string // of members, reply, and message_fax, what it has
	}{
		"nothing denied":         {`{}`, "agents people slack linear", []string{"members", "reply", "message_fax"}},
		"agents denied":          {`{"denied": ["message_agent"]}`, "people slack linear", []string{"members", "reply", "message_fax"}},
		"slack denied":           {`{"denied": ["message_slack"]}`, "agents linear", []string{"members", "reply", "message_fax"}},
		"made with a catalog":    {`{"denied": ["app:", "app:message_slack", "app:message_linear", "message_linear"]}`, "agents people slack", []string{"members", "reply"}},
		"no place left":          {`{"denied": ["app:", "app:message_slack", "app:message_linear", "message_linear", "message_slack"]}`, "agents", []string{"members", "reply"}},
		"given one later":        {`{"denied": ["app:", "app:message_slack"], "enabled_writes": ["message_linear"]}`, "agents people slack linear", []string{"members", "reply"}},
		"lists, apps, and faxes": {`{"denied": ["list_people", "message_app", "message_fax"]}`, "agents slack linear", nil},
		"already renamed":        {`{"grants": 1, "denied": ["send_to_people"]}`, "agents slack linear", []string{"members", "reply", "message_fax"}},
	} {
		var c hire
		requiretest.NoError(t, json.Unmarshal([]byte(tc.stored), &c))
		for range 2 { // stored again, it reads the same
			tools := agentToolsWithSources(c, posts, func() []sdk.AgentSource { return nil })
			var sends, others []string
			for _, tool := range tools {
				if to, ok := strings.CutPrefix(tool, hireapi.SendsTo); ok {
					sends = append(sends, to)
				} else if slices.Contains([]string{"members", "reply", "message_fax"}, tool) {
					others = append(others, tool)
				}
			}
			if strings.Join(sends, " ") != tc.sends || !slices.Equal(others, tc.others) {
				t.Errorf("%s: it sends to %v and has %v, want %s and %v", name, sends, others, tc.sends, tc.others)
			}
			raw, _ := json.Marshal(c)
			c = hire{}
			requiretest.NoError(t, json.Unmarshal(raw, &c))
		}
	}
}

// stateHost keeps one hire, over fakeRepoHost's extension tools.
type stateHost struct {
	fakeRepoHost
	c hire
}

func (h *stateHost) Update(_ context.Context, _, _ string, v any, fn func() error) error {
	v.(*orgState).Agents = map[string]*hire{"ops": &h.c}
	return fn()
}

// Taking back a tool that changed never gives it to a hire that was denied it.
func TestATakenBackToolStaysDenied(t *testing.T) {
	h := &stateHost{fakeRepoHost: fakeRepoHost{connected: true, tools: fakeRepoTools()}}
	e := Ext{host: h}
	for _, fresh := range []bool{true, false} {
		h.c = hire{E2BSealed: "test", Repos: []string{"*"}}
		requiretest.NoError(t, e.apply("org", &h.c, hireapi.Settings{Allow: []string{"git_comment"}, Deny: []string{"git_read_pr"}}, fresh))
		requiretest.That(t, e.agentHas(t.Context(), "org", h.c, "git_comment") && !e.agentHas(t.Context(), "org", h.c, "git_read_pr"), "made with %+v", h.c)
		requiretest.NoError(t, e.DropTools(t.Context(), "org", []string{"git_comment", "git_read_pr"}))
		requiretest.That(t, !e.agentHas(t.Context(), "org", h.c, "git_comment") && !e.agentHas(t.Context(), "org", h.c, "git_read_pr"), "after it was taken back: %+v", h.c)
	}
}

// An extension's tools take no name of the core's, and let a hire send nowhere but to that extension.
func TestAnExtensionsToolsKeepToTheirNames(t *testing.T) {
	var tools []sdk.RegisteredTool
	for _, name := range []string{"start_agent", "bash", "send", "send_to_agents", "send_to_slack", "send_to_fax", "fax_read"} {
		tools = append(tools, sdk.RegisteredTool{Extension: "fax", Tool: sdk.ToolSpec{Name: name, Description: "On fax."}})
	}
	tools = append(tools, sdk.RegisteredTool{Extension: "other", Tool: sdk.ToolSpec{Name: "fax_read"}})
	e := &Ext{host: &fakeRepoHost{connected: true, tools: tools}}
	var got []string
	for _, rt := range e.catalog(t.Context(), "acme") {
		got = append(got, rt.Tool.Name)
	}
	requiretest.Equal(t, strings.Join(got, " "), "send_to_fax fax_read")
	specs := e.toolsFor(t.Context(), "acme", []string{"send_to_fax", "send_to_slack", "fax_read"})
	requiretest.That(t, len(specs) == 2 && specs[1].Name == sendTool && strings.Contains(specs[1].Description, "On fax."), "%+v", specs)
	props := specs[1].Schema["properties"].(map[string]any)
	appProp, ok := props["app"].(map[string]any)
	requiretest.That(t, ok && strings.Contains(appProp["description"].(string), "fax"), "send app schema: %+v", props)

	withPeople := e.toolsFor(t.Context(), "acme", []string{hireapi.SendsTo + hireapi.SendPeople, "send_to_fax"})
	requiretest.Equal(t, len(withPeople), 1)
	appDesc := withPeople[0].Schema["properties"].(map[string]any)["app"].(map[string]any)["description"].(string)
	requiretest.That(t, strings.Contains(appDesc, "console") && strings.Contains(appDesc, "fax"), "send app desc: %q", appDesc)

	agentsOnly := e.toolsFor(t.Context(), "acme", []string{hireapi.SendsTo + hireapi.SendAgents})
	requiretest.Equal(t, len(agentsOnly), 1)
	_, hasApp := agentsOnly[0].Schema["properties"].(map[string]any)["app"]
	requiretest.That(t, !hasApp, "agents-only send should not advertise app: %+v", agentsOnly[0].Schema)
}

// A hire acts for whoever the server knows sent the message it is on, and for nobody when it knows of none. One that came
// with an API key is its person's request only where the key may start agents.
func TestAHireActsForWhoSentTheMessage(t *testing.T) {
	c := hire{Name: "ops", Turn: "m"}
	for _, tc := range []struct {
		j    job
		want string
	}{
		{job{ID: "m"}, ""},
		{job{ID: "m", Requester: "u_ada"}, "u_ada"},
		{job{ID: "m", OrgKey: "key_1", KeyOwner: "u_ada"}, ""},
		{job{ID: "m", OrgKey: "key_1", KeyOwner: "u_ada", Requester: "u_ada"}, "u_ada"},
		{job{ID: "m", OrgKey: "key_2", App: &agentapi.App{Message: "1"}}, ""},
	} {
		c.Pending = []job{tc.j}
		if got := (&Ext{}).toolCaller("acme", c, nil); got.Requester != tc.want || got.Keyed != (tc.j.OrgKey != "") {
			t.Errorf("%+v: requester %q, keyed %t", tc.j, got.Requester, got.Keyed)
		}
	}

	// With messages from two people it acts for neither, from when the model has read the second.
	c.Pending = []job{{ID: "m", Requester: "u_ada"}, {ID: "again", Requester: "u_ada", Steer: "m"}, {ID: "bob", Requester: "u_bob", Steer: "m"}}
	for _, tc := range []struct {
		seen    []string
		want    string
		several bool
	}{{[]string{}, "u_ada", false}, {[]string{"again"}, "u_ada", false}, {[]string{"again", "bob"}, "", true}, {nil, "", true}} {
		got := (&Ext{}).toolCaller("acme", c, tc.seen)
		requiretest.That(t, got.Requester == tc.want && got.Several == tc.several, "seen %v: acts for %q, several %t", tc.seen, got.Requester, got.Several)
	}
}
