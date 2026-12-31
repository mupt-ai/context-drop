package github

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

type triggerHost struct {
	memoryHost
	state       triggerState
	unavailable bool
	events      []string
	facts       []*sdk.TriggerFacts
	history     subscriptions
	failHistory bool
}

func (h *triggerHost) Log() *slog.Logger { return slog.Default() }
func (h *triggerHost) Each(_ string, fn func(string, json.RawMessage) error) error {
	raw, _ := json.Marshal(h.record)
	return fn("acme", raw)
}
func (h *triggerHost) Get(name, org string, v any) (bool, error) {
	if name == watchStore {
		if h.failHistory {
			return false, fmt.Errorf("unavailable")
		}
		*v.(*subscriptions) = h.history
		return true, nil
	}
	if name == triggerStore {
		*v.(*triggerState) = h.state
		return true, nil
	}
	return h.memoryHost.Get(name, org, v)
}
func (h *triggerHost) Update(_ context.Context, _, _ string, v any, fn func() error) error {
	st := v.(*triggerState)
	*st = h.state
	if err := fn(); err != nil {
		return err
	}
	h.state = *st
	return nil
}
func (h *triggerHost) TriggerScopes(_ context.Context, _ string, name string) ([]string, error) {
	if h.unavailable {
		return nil, fmt.Errorf("temporarily unavailable")
	}
	if name != redTrigger {
		return nil, nil
	}
	return []string{"octo/docs"}, nil
}
func (h *triggerHost) PublishTrigger(ctx context.Context, org, name, resource, id, text string) error {
	h.facts = append(h.facts, sdk.TriggerFactsOf(ctx))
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
			var in struct{ Variables map[string]any }
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Variables["repo"] != "docs" {
				t.Error("out of scope")
			}
			fmt.Fprintf(w, `{"data":{"repository":{"nameWithOwner":"octo/docs","pullRequests":{"nodes":[{"number":42,"state":"OPEN","title":"untrusted","headRefOid":"abc","commits":{"nodes":[{"commit":{"oid":"abc","statusCheckRollup":{"state":%q}}}]}}]}}}}`, state)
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
			h.failHistory = true
			e.scanTriggers(t.Context())
			if h.state.Revision != 2 {
				t.Fatal("consumed event before work history was available")
			}
			h.failHistory = false
		}
		e.scanTriggers(t.Context())
		if len(h.events) != []int{0, 0, 1, 1, 1, 2}[i] {
			t.Fatalf("poll %d: %v", i, h.events)
		}
	}
	if e.advanceSnapshot(t.Context(), "acme", h.state) {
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

func TestMergeCarriesOnlyScopedWorkAndStructuredFacts(t *testing.T) {
	h := &triggerHost{}
	pat, _ := h.Seal("secret")
	since := time.Now().UTC()
	h.record = install{PAT: pat, Account: "octo", Since: since}
	h.history.Work = []itemWork{
		{subscriber, "octo/docs", 42, since},
		{"different-pr", "octo/docs", 43, since},
		{"different-repo", "octo/app", 42, since},
		{"before-reconnect", "octo/docs", 42, since.Add(-time.Hour)},
	}
	state := "OPEN"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/repos":
			fmt.Fprint(w, `[{"full_name":"octo/docs"}]`)
		case "/graphql":
			fmt.Fprintf(w, `{"data":{"repository":{"nameWithOwner":"octo/docs","pullRequests":{"nodes":[{"number":42,"state":%q,"author":{"login":"shared"},"baseRefName":"main","mergedBy":{"login":"alice"},"labels":{"nodes":[{"name":"bug"}]},"assignees":{"nodes":[{"login":"bob"}]}}]}}}}`, state)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	defer srv.Close()
	e := &Ext{host: h, base: srv.URL}
	poll := func() { e.checkOrg(t.Context(), h, "acme", map[string][]string{"pr-merged": {"octo/docs"}}) }
	poll()
	state = "MERGED"
	poll()
	poll()
	if len(h.events) != 1 || !strings.Contains(h.events[0], "pr-merged octo/docs") {
		t.Fatal(h.events)
	}
	facts := h.facts[0]
	if facts == nil || !slices.Equal(facts.Workers, []string{subscriber}) {
		t.Fatal(facts)
	}
	for k, v := range map[string]string{"author": "shared", "assignee": "bob", "branch": "main", "label": "bug", "merged_by": "alice", "number": "42", "repository": "octo/docs"} {
		if !slices.Equal(facts.Values[k], []string{v}) {
			t.Errorf("%s missing: %v", k, facts)
		}
	}
}

func TestEventTransitions(t *testing.T) {
	at := time.Now()
	p := item{CreatedAt: at.Add(time.Second)}
	old := observation{State: "OPEN", Reviewers: []string{"alice"}, Head: "one", Check: "FAILURE"}
	now := observation{State: "OPEN", Reviewers: []string{"alice", "bob"}, Head: "two", Check: "SUCCESS"}
	if got := p.changes(false, old, now, true, at); !slices.Equal(got, []string{"review-requested", "pr-pushed", "pr-green"}) {
		t.Fatal(got)
	}
	if got := p.facts("team/demo", "review-requested", old, now).Values["reviewer"]; !slices.Equal(got, []string{"bob"}) {
		t.Fatal(got)
	}
	if got := p.changes(false, now, now, true, at); len(got) != 0 {
		t.Fatal(got)
	}
	if got := p.changes(false, observation{}, now, false, at); !slices.Contains(got, "pr-opened") {
		t.Fatal(got)
	}
	now = observation{State: "OPEN", Assignees: []string{"ops"}, Labels: []string{"bug"}}
	if got := p.changes(true, observation{}, now, false, at); !slices.Equal(got, []string{"issue-opened", "issue-assigned", "issue-labeled"}) {
		t.Fatal(got)
	}
	for _, issue := range []bool{true, false} {
		if got := p.changes(issue, now, observation{State: "CLOSED"}, true, at); len(got) != 1 || !strings.HasSuffix(got[0], "-closed") {
			t.Fatal(got)
		}
	}
}

func TestUnreadableChecksAreNotTransitions(t *testing.T) {
	p := item{State: "OPEN", HeadRefOid: "abc"}
	for _, state := range []string{"FAILURE", "ERROR", "SUCCESS"} {
		known := observation{State: "OPEN", Head: "abc", Check: state}
		initial := p.observe(observation{})
		gap := p.observe(known)
		if initial.Check != "" || gap.Check != state {
			t.Fatal(initial, gap)
		}
		for _, old := range []observation{initial, gap} {
			if got := p.changes(false, old, known, true, time.Now()); len(got) != 0 {
				t.Fatalf("false transition %v", got)
			}
		}
		pending := p.observe(observation{State: "OPEN", Head: "abc", Check: "PENDING"})
		if got := p.changes(false, pending, known, true, time.Now()); len(got) != 1 {
			t.Fatalf("dropped transition %v", got)
		}
		if changed := (item{State: "OPEN", HeadRefOid: "def"}).observe(known); changed.Check != "" {
			t.Fatal("inherited previous head status")
		}
	}
}

func TestFastChecksAndPollBoundary(t *testing.T) {
	since := time.Unix(100, 500000000)
	p := item{State: "OPEN", CreatedAt: since.Truncate(time.Second)}
	for result, want := range map[string]string{"SUCCESS": "pr-green", "FAILURE": redTrigger, "ERROR": redTrigger} {
		now := observation{State: "OPEN", Head: "new", Check: result}
		if got := p.changes(false, observation{}, now, false, since); !slices.Equal(got, []string{"pr-opened", want}) {
			t.Fatal(got)
		}
		if got := p.changes(false, observation{}, now, false, time.Time{}); len(got) != 0 {
			t.Fatal("replayed baseline", got)
		}
		var head item
		if err := json.Unmarshal([]byte(`{"state":"OPEN","headRefOid":"new","commits":{"nodes":[{"commit":{"oid":"new","statusCheckRollup":null}}]}}`), &head); err != nil {
			t.Fatal(err)
		}
		pending := head.observe(observation{State: "OPEN", Head: "old", Check: "SUCCESS"})
		if got := head.changes(false, pending, now, true, since); !slices.Equal(got, []string{want}) {
			t.Fatal("missed first result on push", got)
		}
		if got := head.changes(false, now, head.observe(now), true, since); len(got) != 0 {
			t.Fatal("replayed result", got)
		}
	}
}
