package groups_test

import (
	"fmt"
	"slices"
	"testing"

	"contextdrop.dev/context-drop/e2e/mods/groups/testhost"
	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
	"contextdrop.dev/context-drop/modkit"
	groups "contextdrop.dev/context-drop/mods/groups/api"
)

func TestPrivateRoster(t *testing.T) {
	db := demo.FreshDatabase(t)
	consumer := modkit.Definition{Name: "messenger", Requires: map[string]string{groups.Name: "1.0.0"}, Permissions: []string{groups.ExpandMethod},
		Methods: map[string]modkit.Method{"resolve": modkit.Handle("Expand an address", groups.Resolve)}}
	h := testhost.Start(t, db, "org", nil, consumer)
	owner, member, other := h.As("person:a"), h.As("agent:b"), h.As("person:b")
	g, err := groups.Create(owner, groups.CreateInput{Name: " Team ", Members: []string{"agent:b", "agent:b", "person:a"}})
	want := []string{"agent:b", "person:a"}
	if err != nil || g.Name != "Team" || g.Owner != "person:a" || !slices.Equal(g.Members, want) {
		t.Fatal(g, err)
	}
	got, err := modkit.Invoke[[]string](member, "messenger.resolve", "group:"+g.ID)
	if err != nil || !slices.Equal(got, want) {
		t.Fatal(got, err)
	}
	_, err = modkit.Invoke[[]string](other, "messenger.resolve", "group:"+g.ID)
	testhost.Reject(t, err, "not_found")
	if ok, err := groups.Access(other, g.ID); err != nil || ok {
		t.Fatal(ok, err)
	}
	if rows, err := groups.List(other, groups.ListInput{}); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if rows, err := groups.List(member, groups.ListInput{}); err != nil || len(rows) != 1 || rows[0].ID != g.ID {
		t.Fatal(rows, err)
	}
	if rows, err := groups.List(member, groups.ListInput{After: g.ID}); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	_, err = groups.Add(member, g.ID, "person:b")
	testhost.Reject(t, err, "not_found")
	_, err = groups.Remove(owner, g.ID, "person:a")
	testhost.Reject(t, err, "not_found")
	_, err = groups.Delete(member, g.ID)
	testhost.Reject(t, err, "not_found")
	_, err = owner.Invoke(groups.AccessMethod, []byte(`{"id":"`+g.ID+`","caller":"agent:b"}`))
	testhost.Reject(t, err, "invalid_input")
	_, err = groups.Get(testhost.Start(t, db, "other", nil).As("person:a"), g.ID)
	testhost.Reject(t, err, "not_found")
	h.Close(t)
	h = testhost.Start(t, db, "org", nil)
	owner = h.As("person:a")
	if _, err := groups.Remove(owner, g.ID, "agent:b"); err != nil {
		t.Fatal(err)
	}
	_, err = groups.Expand(h.As("agent:b"), g.ID)
	testhost.Reject(t, err, "not_found")
	if _, err := groups.Delete(owner, g.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := groups.Access(owner, g.ID); err != nil || ok {
		t.Fatal(ok, err)
	}
}

func TestCapacity(t *testing.T) {
	h := testhost.Start(t, demo.FreshDatabase(t), "org", nil)
	owner := h.As("machine:a")
	members := make([]string, groups.MaxMembers)
	for i := range members {
		members[i] = fmt.Sprintf("key:k%d", i)
	}
	_, err := groups.Create(owner, groups.CreateInput{Name: "full", Members: members})
	testhost.Reject(t, err, "invalid_input")
	g, err := groups.Create(owner, groups.CreateInput{Name: "full", Members: members[1:]})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := groups.Add(owner, g.ID, members[1]); err != nil {
		t.Fatal(err)
	}
	_, err = groups.Add(owner, g.ID, members[0])
	testhost.Reject(t, err, "invalid_input")
	_, err = groups.Add(owner, g.ID, "group:"+g.ID)
	testhost.Reject(t, err, "invalid_input")
}
