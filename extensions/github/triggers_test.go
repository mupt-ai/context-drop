package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type triggerHost struct {
	memoryHost
	state       redState
	unavailable bool
	events      []string
}

func (h *triggerHost) Each(_ string, fn func(string, json.RawMessage) error) error {
	raw, _ := json.Marshal(h.record)
	return fn("acme", raw)
}
func (h *triggerHost) Get(name, org string, v any) (bool, error) {
	if name == redStore {
		*v.(*redState) = h.state
		return true, nil
	}
	return h.memoryHost.Get(name, org, v)
}
func (h *triggerHost) Update(_ context.Context, _, _ string, v any, fn func() error) error {
	st := v.(*redState)
	*st = h.state
	if err := fn(); err != nil {
		return err
	}
	h.state = *st
	return nil
}
func (h *triggerHost) TriggerScopes(context.Context, string, string) ([]string, error) {
	if h.unavailable {
		return nil, fmt.Errorf("temporarily unavailable")
	}
	return []string{"octo/docs"}, nil
}
func (h *triggerHost) PublishTrigger(_ context.Context, org, name, resource, id, text string) error {
	h.events = append(h.events, strings.Join([]string{org, name, resource, id, text}, " "))
	return nil
}

func TestRedTransition(t *testing.T) {
	h := &triggerHost{}
	pat, _ := h.Seal("secret")
	h.record = install{PAT: pat, Account: "octo"}
	state := "FAILURE"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("not authenticated")
		}
		switch r.URL.Path {
		case "/user/repos":
			fmt.Fprint(w, `[{"full_name":"octo/docs"},{"full_name":"octo/private"}]`)
		case "/graphql":
			var in struct{ Variables map[string]string }
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Variables["repo"] != "docs" {
				t.Error("out of scope")
			}
			fmt.Fprintf(w, `{"data":{"repository":{"nameWithOwner":"octo/docs","pullRequests":{"nodes":[{"number":42,"title":"untrusted","headRefOid":"abc","commits":{"nodes":[{"commit":{"oid":"abc","statusCheckRollup":{"state":%q}}}]}}]}}}}`, state)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	defer srv.Close()
	e := &Ext{host: h, base: srv.URL}
	for i, s := range []string{"FAILURE", "SUCCESS", "FAILURE", "ERROR", "PENDING", "ERROR"} {
		state = s
		if i == 2 {
			h.unavailable = true
			e.scanTriggers(t.Context())
			if h.state.Revision != 2 || len(h.state.Repos) != 1 {
				t.Fatal("lost baseline during lookup failure")
			}
			h.unavailable = false
		}
		e.scanTriggers(t.Context())
		if len(h.events) != []int{0, 0, 1, 1, 1, 2}[i] {
			t.Fatalf("poll %d: %v", i, h.events)
		}
	}
	if e.advanceChecks(t.Context(), "acme", h.state) {
		t.Fatal("second replica claimed same observation")
	}
	e.checkOrg(t.Context(), h, "acme", nil)
	if len(h.state.Repos) != 0 {
		t.Fatal("kept inactive baseline")
	}
	if h.events[0] != "acme pr-red octo/docs 42-3 CI failed on octo/docs#42." || h.events[0] == h.events[1] {
		t.Fatal(h.events)
	}
}
