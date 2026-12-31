package cloud

import (
	"context"

	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type testCloudIssuer struct {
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
	since := time.Now().UTC().Format(time.RFC3339Nano)
	var issuer Issuer
	s := Grants{Member: func(org, user string) (string, string, bool, error) {
		return "Alice", since, org == "acme" && user == "alice", nil
	}, Issuer: func() Issuer { return issuer }}
	repo := "octo/one"
	g := cloudGrant{Org: "acme", User: "alice", Since: since, Repo: &repo, App: 42, Expires: time.Now().Add(time.Hour), Credentials: map[string]any{"opencode": map[string]any{"opencode": map[string]string{"type": "api", "key": "synthetic"}}}}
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
		if got, err := s.Credentials(t.Context(), org, user, repo); err != errCloudGrant || got != nil {
			t.Fatal("unexpected credential access")
		}
	}
	write(g)
	deny("acme", "alice", repo)
	ext := &testCloudIssuer{}
	issuer = ext
	got, err := s.Credentials(t.Context(), "acme", "alice", repo)
	if err != nil || got["github"] != "synthetic-token" || got["opencode"] == nil || len(got) != 2 {
		t.Fatalf("missing grant: %v", err)
	}
	deny("other", "alice", repo)
	deny("acme", "other", repo)
	deny("acme", "alice", "octo/two")
	deny("acme", "alice", "")
	write(g, g)
	deny("acme", "alice", repo)
	for _, mutate := range []func(*cloudGrant){
		func(g *cloudGrant) { g.Since = "previous" },
		func(g *cloudGrant) { g.Expires = time.Now().Add(-time.Minute) },
		func(g *cloudGrant) { g.Repo = nil },
		func(g *cloudGrant) { g.Credentials = map[string]any{"github": "forbidden"} },
	} {
		bad := g
		mutate(&bad)
		write(bad)
		deny("acme", "alice", repo)
	}
	write(g)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	deny("acme", "alice", repo)
	if ext.calls != 1 {
		t.Fatalf("issued %d times", ext.calls)
	}
}
