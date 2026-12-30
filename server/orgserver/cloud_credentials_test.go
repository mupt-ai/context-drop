package orgserver

import (
	"context"
	"contextdrop.dev/context-drop/extensions/sdk"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type testCloudIssuer struct {
	sdk.Extension
	calls int
}

func (*testCloudIssuer) Name() string { return "synthetic" }
func (i *testCloudIssuer) CloudRepositoryToken(_ context.Context, org string, id int64, repo string) (string, error) {
	if org != "acme" || id != 42 || repo != "octo/one" {
		return "", errCloudGrant
	}
	i.calls++
	return "synthetic-token", nil
}
func TestCloudLocalGrant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grants")
	t.Setenv("CDROP_CLOUD_GRANTS_FILE", path)
	t.Setenv("CDROP_CLOUD_CREDENTIALS_URL", "")
	t.Setenv("CDROP_CLOUD_CREDENTIALS_TOKEN", "")
	s := newOrg(t).server
	alice, err := s.store.SignIn("github", "u1", "alice@acme.test", "Alice")
	if err != nil {
		t.Fatal(err)
	}
	since := now()
	if _, err := s.store.db.Exec("INSERT INTO org_members (org,user_id,role,added_at) VALUES (?,?,?,?)", "acme", alice.ID, roleMember, since); err != nil {
		t.Fatal(err)
	}
	repo := "octo/one"
	g := cloudGrant{Org: "acme", User: alice.ID, Since: since, Repo: &repo, App: 42, Expires: time.Now().Add(time.Hour), Credentials: map[string]any{"opencode": map[string]any{"opencode": map[string]string{"type": "api", "key": "synthetic"}}}}
	write := func(grants ...cloudGrant) {
		b, err := json.Marshal(grants)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	deny := func(org, user, repo string) {
		t.Helper()
		if got, err := s.cloudCredentials(t.Context(), org, user, repo); err != errCloudGrant || got != nil {
			t.Fatal("unexpected credential access")
		}
	}
	write(g)
	deny("acme", alice.ID, repo)
	ext := &testCloudIssuer{}
	if err := s.registry().Register("", sdk.NewLocalBinding(ext, nil)); err != nil {
		t.Fatal(err)
	}
	got, err := s.cloudCredentials(t.Context(), "acme", alice.ID, repo)
	if err != nil || got["github"] != "synthetic-token" || got["opencode"] == nil || len(got) != 2 {
		t.Fatalf("missing grant: %v", err)
	}
	deny("other", alice.ID, repo)
	deny("acme", "other", repo)
	deny("acme", alice.ID, "octo/two")
	deny("acme", alice.ID, "")
	write(g, g)
	deny("acme", alice.ID, repo)
	for _, mutate := range []func(*cloudGrant){
		func(g *cloudGrant) { g.Since = "previous" },
		func(g *cloudGrant) { g.Expires = time.Now().Add(-time.Minute) },
		func(g *cloudGrant) { g.Repo = nil },
		func(g *cloudGrant) { g.Credentials = map[string]any{"github": "forbidden"} },
	} {
		bad := g
		mutate(&bad)
		write(bad)
		deny("acme", alice.ID, repo)
	}
	write(g)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	deny("acme", alice.ID, repo)
	if ext.calls != 1 {
		t.Fatalf("issued %d times", ext.calls)
	}
}
