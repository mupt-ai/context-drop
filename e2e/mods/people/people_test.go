package people

import (
	"encoding/json"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/e2e/mods/internal/demo"
)

type profile struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Email   string `json:"email"`
	Avatar  string `json:"avatar_url"`
	Created string `json:"created_at"`
	Updated string `json:"updated_at"`
}

func TestDirectory(t *testing.T) {
	db := demo.FreshDatabase(t)
	dir := demo.Build(t)
	host := demo.Start(t, dir, db, "primary")
	run := func(args ...string) string {
		t.Helper()
		out, err := host.CLI(t, args...)
		if err != nil {
			t.Fatalf("%v: %s (%v)", args, out, err)
		}
		return out
	}
	reject := func(code string, args ...string) {
		t.Helper()
		out, err := host.CLI(t, args...)
		if err == nil || !strings.Contains(out, code) {
			t.Fatalf("%v: expected %s, got %s (%v)", args, code, out, err)
		}
	}
	person := func(args ...string) profile {
		t.Helper()
		out := run(append([]string{"people"}, args...)...)
		var p profile
		if err := json.Unmarshal([]byte(out), &p); err != nil || p.ID == "" || p.Created == "" || p.Updated == "" {
			t.Fatalf("invalid profile: %s (%v)", out, err)
		}
		return p
	}
	page := func(args ...string) []profile {
		t.Helper()
		out := run(append([]string{"people", "list", "--print-json"}, args...)...)
		var people []profile
		if err := json.Unmarshal([]byte(out), &people); err != nil || people == nil {
			t.Fatalf("invalid page: %s", out)
		}
		return people
	}
	catalog := run("mods", "--json")
	for _, method := range []string{"create", "get", "list", "update", "delete"} {
		if !strings.Contains(catalog, "people."+method) {
			t.Fatal("missing", method)
		}
	}
	if strings.Contains(catalog, "storage.") {
		t.Fatal("storage exposed")
	}
	reject("unknown relay method", "call", "storage.query", "--json", `{"name":"list","args":{}}`)
	reject("invalid_input", "people", "create", "--json", `{"name":"Ada","org_id":"other"}`)
	reject("invalid_input", "people", "create", "--name", "   ")
	reject("invalid_input", "people", "get", "invalid")
	if len(page()) != 0 {
		t.Fatal("expected an empty directory")
	}

	ada := person("create", "--name", " Ada O'Neil ", "--email", "Ada@Example.org", "--avatar_url", "https://example.org/a")
	if ada.Name != "Ada O'Neil" || ada.Email != "ada@example.org" || ada.Avatar != "https://example.org/a" {
		t.Fatal(ada)
	}
	reject("conflict", "people", "create", "Duplicate", "--email", ada.Email)
	grace := person("create", "Grace")
	reject("conflict", "people", "update", grace.ID, "--email", ada.Email)
	if got := person("get", grace.ID); got != grace {
		t.Fatal("failed update changed profile", got)
	}
	rows := page()
	if len(rows) != 2 || rows[0].ID >= rows[1].ID {
		t.Fatal("invalid order", rows)
	}
	if first := page("--limit", "1"); len(first) != 1 || first[0] != rows[0] {
		t.Fatal("invalid first page", first)
	}
	if second := page("--limit", "1", "--after", rows[0].ID); len(second) != 1 || second[0] != rows[1] {
		t.Fatal("invalid second page", second)
	}
	if table := run("people", "list"); !strings.Contains(table, ada.Name) || !strings.Contains(table, grace.Name) {
		t.Fatal(table)
	}
	updated := person("update", ada.ID, "--name", "Ada", "--avatar_url=")
	if updated.ID != ada.ID || updated.Email != ada.Email || updated.Avatar != "" || updated.Name != "Ada" || updated.Created != ada.Created || updated.Updated == ada.Updated {
		t.Fatal(updated)
	}
	reject("invalid_input", "people", "update", ada.ID)
	reject("invalid_input", "people", "list", "--limit", "101")

	// The host selects the namespace. Both hosts use the same physical database.
	primary := host
	host = demo.Start(t, dir, db, "other")
	if len(page()) != 0 {
		t.Fatal("other organization saw primary profiles")
	}
	reject("not_found", "people", "get", ada.ID)
	person("create", "Other", "--email", ada.Email)
	host.Stop()
	primary.Stop()
	host = demo.Start(t, dir, db, "primary")
	if got := person("get", ada.ID); got != updated {
		t.Fatal("profile changed across restart", got)
	}
	cleared := person("update", "--json", `{"id":"`+ada.ID+`","email":""}`)
	if cleared.Email != "" || cleared.Name != "Ada" {
		t.Fatal(cleared)
	}
	if gone := person("delete", ada.ID); gone != cleared {
		t.Fatal(gone)
	}
	reject("not_found", "people", "get", ada.ID)
	reject("not_found", "people", "update", ada.ID, "--name", "Missing")
	reject("not_found", "people", "delete", ada.ID)
	if left := page(); len(left) != 1 || left[0] != grace {
		t.Fatal(left)
	}
}
