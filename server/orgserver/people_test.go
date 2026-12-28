package orgserver

import (
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
)

// cdrop lists an org's people and groups beside its agents, each by the name people type, and says whose each agent is.
func TestAListShowsEveryone(t *testing.T) {
	l := newLab(t)
	ctx := t.Context()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/api", "main", "", "2026-11-17T12:00:00Z")}}, pool.AcceptOrg)
	l.add(l.invite(l.bob), &fakeMachine{name: "bobbox", agents: []pool.Agent{agent("bobbox", "cx-00000002", "/work/web", "main", "", "2026-11-17T11:00:00Z")}}, pool.AcceptOrg)
	waitFor(t, "both machines to report", func() bool { a, _ := laptop.List(ctx, pool.Selector{}); return len(a) == 2 })
	_, err := l.server.SetGroup("lab", "", "devs", []string{"bob", "laptop/cc-00000001"})
	requiretest.NoError(t, err)

	list := func(q pool.ListQuery) string {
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
		q    pool.ListQuery
		want []string
	}{
		{pool.ListQuery{}, []string{ada, bob, devs, mine, his}},
		{pool.ListQuery{Owner: "me"}, []string{ada, mine}},
		{pool.ListQuery{Owner: "bob"}, []string{bob, his}},
		{pool.ListQuery{Selector: pool.Selector{Kind: pool.KindGroup}}, []string{devs}},
		{pool.ListQuery{Selector: pool.Selector{Machine: "bobbox"}}, []string{his}},
		{pool.ListQuery{Selector: pool.Selector{ID: "Bob"}}, []string{bob}},
		{pool.ListQuery{Selector: pool.Selector{ID: "me"}}, []string{ada}},
		{pool.ListQuery{Selector: pool.Selector{ID: "carol"}}, nil},
		{pool.ListQuery{View: pool.View{Search: []string{"lovelace"}}}, []string{ada}},
	} {
		requiretest.Equal(t, list(tc.q), strings.Join(tc.want, "\n"))
	}
	// The API's IDs name them too.
	_, ids, err := l.server.store.APIAgents("lab")
	requiretest.NoError(t, err)
	groups, err := l.server.store.Groups("lab")
	requiretest.NoError(t, err)
	for id, want := range map[string]string{l.bob.me().User.ID: bob, groups[0].ID: devs, ids["bobbox/cx-00000002"]: his} {
		requiretest.Equal(t, list(pool.ListQuery{Selector: pool.Selector{ID: id}}), want)
	}
	_, err = laptop.ListView(ctx, pool.ListQuery{Owner: "carol"})
	requiretest.Equal(t, code(err), "bad_request")

	// Where someone is notified is theirs to change, in the console: a machine is told where.
	var page struct{ Open string }
	requiretest.NoError(t, laptop.Post(ctx, "links", struct{}{}, &page))
	requiretest.That(t, strings.HasSuffix(page.Open, "/?org=lab#links"), "the page is %q", page.Open)
}
