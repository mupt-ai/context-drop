package orgserver

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

func TestOwnersRenameTheOrg(t *testing.T) {
	l := newLab(t)
	stranger, _ := signInAs(t, l.org, l.p, mallory)
	rename := func(b *browser, name any) int {
		return b.call("PUT", "org/name?org=lab", true, map[string]any{"name": name}, nil)
	}
	shown := func(b *browser) (string, string) {
		return l.state(b).OrgName, b.me().Orgs[0].Name
	}

	if st, me := shown(l.bob); st != "lab" || me != "lab" {
		t.Fatalf("an org with no name shows %q in its state and %q in the org list", st, me)
	}
	if code := rename(l.bob, "Bob's Lab"); code != http.StatusForbidden {
		t.Errorf("a member renaming the org: %d", code)
	}
	if code := rename(stranger, "Mallory's Lab"); code != http.StatusForbidden && code != http.StatusNotFound {
		t.Errorf("someone outside the org renaming it: %d", code)
	}
	for what, name := range map[string]any{
		"too long":       strings.Repeat("é", orgNameMax+1),
		"a line break":   "Lab\nTwo",
		"a tab":          "Lab\tTwo",
		"a null":         "Lab\x00",
		"not a string":   7,
		"no name at all": nil,
	} {
		if code := rename(l.ada, name); code != http.StatusBadRequest {
			t.Errorf("a name with %s: %d", what, code)
		}
	}
	// Without the header every dashboard call carries, another site can't rename it.
	req, _ := http.NewRequest("PUT", l.ada.base+"/api/org/name?org=lab", bytes.NewReader([]byte(`{"name":"Cross"}`)))
	if resp, err := l.ada.c.Do(req); err != nil || resp.StatusCode == http.StatusOK {
		t.Errorf("a rename from another site: %v %v", resp, err)
	}
	if st, _ := shown(l.bob); st != "lab" {
		t.Fatalf("a refused rename changed the name to %q", st)
	}

	if code := rename(l.ada, "  "+strings.Repeat("é", orgNameMax-4)+" Lab  "); code != http.StatusOK {
		t.Fatalf("Ada renaming lab with the longest name: %d", code)
	}
	if code := rename(l.ada, "  Lovelace Lab "); code != http.StatusOK {
		t.Fatalf("Ada renaming lab: %d", code)
	}
	if st, me := shown(l.bob); st != "Lovelace Lab" || me != "Lovelace Lab" {
		t.Fatalf("lab's name for Bob: %q in its state, %q in the org list", st, me)
	}
	// It is kept: another server on the same database shows it.
	if got := newOrgOn(t, l.server.store).server.store.orgName("lab"); got != "Lovelace Lab" {
		t.Fatalf("the name from the database: %q", got)
	}
	if got := logged(t, l.ada, "lab", evOrgRenamed); len(got) != 2 || got[1] != "org.renamed | Ada Lovelace |  | Lovelace Lab" {
		t.Fatalf("log: %q", got)
	}

	// An empty name, or the ID, takes the name away.
	for _, back := range []string{"", "lab"} {
		rename(l.ada, "Again")
		if code := rename(l.ada, back); code != http.StatusOK {
			t.Fatalf("renaming lab to %q: %d", back, code)
		}
		var n int
		l.server.store.db.QueryRow(`SELECT COUNT(*) FROM org_names WHERE org = 'lab'`).Scan(&n)
		if st, me := shown(l.bob); st != "lab" || me != "lab" || n != 0 {
			t.Fatalf("after renaming to %q: %q, %q, %d rows", back, st, me, n)
		}
	}

	// A deleted org takes its name.
	rename(l.ada, "Lovelace Lab")
	if code := l.ada.call("DELETE", "org?org=lab", true, map[string]string{"name": "lab"}, nil); code != http.StatusNoContent {
		t.Fatalf("deleting lab: %d", code)
	}
	if got := l.server.store.orgName("lab"); got != "lab" {
		t.Fatalf("the deleted org's name was kept: %q", got)
	}
}
