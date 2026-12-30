package managed

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/services/server/db"
)

func adminServer(t *testing.T, token string) (*Store, *httptest.Server) {
	d, err := db.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	s, _ := newStore(t, d)
	srv := httptest.NewServer(Admin(s, token, func(org string) bool { return org == "acme" || org == "globex" }))
	t.Cleanup(srv.Close)
	return s, srv
}

func call(t *testing.T, srv *httptest.Server, method, org, token, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+"/v1/admin/orgs/"+org+"/managed", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

const pilotBody = `{"policy": {"enabled": true, "model_micros": 100, "sandbox_seconds": 60, "max_calls": 2, "max_sandboxes": 1}, "by": "alex"}`

func TestOnlyTheOperatorSetsAPolicy(t *testing.T) {
	s, srv := adminServer(t, "admin-secret")
	for _, token := range []string{"", "wrong", "admin-secre", "admin-secret2"} {
		if status, _ := call(t, srv, http.MethodPut, "acme", token, pilotBody); status != http.StatusUnauthorized {
			t.Errorf("token %q: %d", token, status)
		}
	}
	if _, found, _ := s.Policy(ctx, "acme"); found {
		t.Fatal("a policy was set without the admin token")
	}
	// A server with no admin token takes no policy from anyone, even with an empty bearer.
	_, open := adminServer(t, "")
	if status, _ := call(t, open, http.MethodPut, "acme", "", pilotBody); status != http.StatusUnauthorized {
		t.Errorf("no admin token: %d", status)
	}
}

func TestThePolicyIsForAnOrgTheServerHas(t *testing.T) {
	s, srv := adminServer(t, "admin-secret")
	if status, _ := call(t, srv, http.MethodPut, "initech", "admin-secret", pilotBody); status != http.StatusNotFound {
		t.Fatalf("a policy for an org the server lacks: %d", status)
	}
	if _, found, _ := s.Policy(ctx, "initech"); found {
		t.Fatal("a policy is waiting for an org made later under the name")
	}
	for _, body := range []string{`{"by": "alex"}`, `{"policy": {"enabled": true}}`, `{"policy": {"enabled": true, "max_agents": 3}, "by": "alex"}`, `{"policy": {"model_micros": -5}, "by": "alex"}`} {
		if status, _ := call(t, srv, http.MethodPut, "acme", "admin-secret", body); status != http.StatusBadRequest {
			t.Errorf("%s: %d", body, status)
		}
	}
}

func TestTheOperatorSeesWhatAnOrgHasSpent(t *testing.T) {
	s, srv := adminServer(t, "admin-secret")
	if status, _ := call(t, srv, http.MethodGet, "acme", "admin-secret", ""); status != http.StatusNotFound {
		t.Fatalf("an org with no policy: %d", status)
	}
	status, out := call(t, srv, http.MethodPut, "acme", "admin-secret", pilotBody)
	if status != http.StatusOK {
		t.Fatalf("put: %d %v", status, out)
	}
	must(t, s.Hold(ctx, "acme", Model, "a", 40))
	must(t, s.Settle(ctx, "acme", Model, "a", 25, "r"))
	must(t, s.Hold(ctx, "acme", Model, "b", 30))
	status, out = call(t, srv, http.MethodGet, "acme", "admin-secret", "")
	if status != http.StatusOK {
		t.Fatalf("get: %d %v", status, out)
	}
	model := out["usage"].(map[string]any)["model"].(map[string]any)
	if out["period"] != "2026-12" || model["spent"] != 25.0 || model["held"] != 30.0 || model["cap"] != 100.0 || model["open"] != 1.0 {
		t.Fatalf("got %v", out)
	}
	// Another org sees none of it.
	if status, _ := call(t, srv, http.MethodGet, "globex", "admin-secret", ""); status != http.StatusNotFound {
		t.Fatalf("globex: %d", status)
	}
}

func TestAPolicyTheStoreCouldNotKeepIsTheServersFailure(t *testing.T) {
	s, srv := adminServer(t, "admin-secret")
	s.db.Close()
	if status, _ := call(t, srv, http.MethodPut, "acme", "admin-secret", pilotBody); status != http.StatusInternalServerError {
		t.Fatalf("a policy the database did not take: %d", status)
	}
}
