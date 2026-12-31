package orgserver

import (
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// cdrop lists an org's people and groups beside its agents, each by the name people type, and says whose each agent is.
func TestAListShowsEveryone(t *testing.T) {
	l := newLab(t)
	ctx := t.Context()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop", agents: []agentapi.Agent{agent("laptop", "cc-00000001", "/work/api", "main", "", "2026-11-17T12:00:00Z")}}, agentapi.AcceptOrg)
	l.add(l.invite(l.bob), &fakeMachine{name: "bobbox", agents: []agentapi.Agent{agent("bobbox", "cx-00000002", "/work/web", "main", "", "2026-11-17T11:00:00Z")}}, agentapi.AcceptOrg)
	waitFor(t, "both machines to report", func() bool { a, _ := laptop.List(ctx, agentapi.Selector{}); return len(a) == 2 })
	_, err := l.server.SetGroup("lab", "", "devs", []string{"bob", "laptop/cc-00000001"})
	requiretest.NoError(t, err)

	list := func(q agentapi.ListQuery) string {
		t.Helper()
		q.View.All = true
		page, err := laptop.ListView(ctx, q)
		requiretest.NoError(t, err)
		var out []string
		for _, m := range page.Members {
			row := m.TypedAs() + " " + m.Kind + " " + m.Name
			if m.Owner != nil {
				row += " @" + m.Owner.Handle
			}
			out = append(out, strings.TrimSpace(row))
		}
		return strings.Join(out, "\n")
	}
	const ada, bob, devs, mine, his = "ada person Ada Lovelace @ada", "bob person Bob @bob", "devs group bob, laptop/cc-00000001", "laptop/cc-00000001 claude  @ada", "bobbox/cx-00000002 claude  @bob"
	for _, tc := range []struct {
		q    agentapi.ListQuery
		want []string
	}{
		{agentapi.ListQuery{}, []string{ada, bob, devs, mine, his}},
		{agentapi.ListQuery{Owner: "me"}, []string{ada, mine}},
		{agentapi.ListQuery{Owner: "bob"}, []string{bob, his}},
		{agentapi.ListQuery{Selector: agentapi.Selector{Kind: agentapi.KindGroup}}, []string{devs}},
		{agentapi.ListQuery{Selector: agentapi.Selector{Machine: "bobbox"}}, []string{his}},
		{agentapi.ListQuery{Selector: agentapi.Selector{ID: "Bob"}}, []string{bob}},
		{agentapi.ListQuery{Selector: agentapi.Selector{ID: "me"}}, []string{ada}},
		{agentapi.ListQuery{Selector: agentapi.Selector{ID: "carol"}}, nil},
		{agentapi.ListQuery{View: agentapi.View{Search: []string{"lovelace"}}}, []string{ada}},
	} {
		requiretest.Equal(t, list(tc.q), strings.Join(tc.want, "\n"))
	}
	// The API's IDs name them too.
	_, ids, err := l.server.store.APIAgents("lab")
	requiretest.NoError(t, err)
	groups, err := l.server.store.Groups("lab")
	requiretest.NoError(t, err)
	for id, want := range map[string]string{l.bob.me().User.ID: bob, groups[0].ID: devs, ids["bobbox/cx-00000002"]: his} {
		requiretest.Equal(t, list(agentapi.ListQuery{Selector: agentapi.Selector{ID: id}}), want)
	}
	_, err = laptop.ListView(ctx, agentapi.ListQuery{Owner: "carol"})
	requiretest.Equal(t, code(err), "bad_request")

	// Where someone is notified is theirs to change, in the console: a machine is told where.
	var page struct{ Open string }
	requiretest.NoError(t, laptop.Post(ctx, "links", struct{}{}, &page))
	requiretest.That(t, strings.HasSuffix(page.Open, "/?org=lab#links"), "the page is %q", page.Open)
}
