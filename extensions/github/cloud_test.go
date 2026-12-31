package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestCloudRepositoryToken(t *testing.T) {
	app, _ := keyForTest(t)
	host := &memoryHost{record: install{ID: 42, Account: "octo"}}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body map[string]any
		want := map[string]any{"repositories": []any{"one"}, "permissions": map[string]any{"contents": "write", "pull_requests": "write", "issues": "read", "checks": "read", "statuses": "read", "actions": "read"}}
		if r.Method != "POST" || r.URL.Path != "/app/installations/42/access_tokens" || json.NewDecoder(r.Body).Decode(&body) != nil || !reflect.DeepEqual(body, want) {
			t.Error("incorrect scope")
		}
		json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprint("synthetic-", calls), "expires_at": time.Now().Add(time.Hour)})
	}))
	defer srv.Close()
	e := &Ext{App: app, host: host, base: srv.URL}
	for _, scope := range []struct {
		org  string
		id   int64
		repo string
	}{
		{"other", 42, "octo/one"}, {"acme", 43, "octo/one"}, {"acme", 42, "other/one"}, {"acme", 42, "octo/one,two"}, {"acme", 0, "octo/one"},
	} {
		if tok, err := e.CloudRepositoryToken(t.Context(), scope.org, scope.id, scope.repo); err == nil || tok != "" {
			t.Fatal("unexpected grant")
		}
	}
	for i := 1; i <= 2; i++ {
		tok, err := e.CloudRepositoryToken(t.Context(), "acme", 42, "octo/one")
		if err != nil || tok != fmt.Sprint("synthetic-", i) {
			t.Fatalf("fresh grant missing: %v", err)
		}
	}
}
