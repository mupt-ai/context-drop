package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

const subscriber = "agent-ops/pi-12345678"

type watchHost struct {
	memoryHost
	mu              sync.Mutex
	st              subscriptions
	deny            string
	replacement     bool
	calls, revokeAt int
	messages        []string
}

func (h *watchHost) Each(_ string, fn func(string, json.RawMessage) error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, _ := json.Marshal(h.st)
	return fn("acme", raw)
}
func (h *watchHost) Update(_ context.Context, _, _ string, v any, fn func() error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := v.(*subscriptions)
	*st = h.st
	if err := fn(); err != nil {
		return err
	}
	h.st = *st
	return nil
}
func (h *watchHost) FollowUp(_ context.Context, in extensionapi.FollowUpRequest) error {
	h.calls++
	if h.replacement || h.calls == h.revokeAt || h.deny != "" || in.Ref != "ref" || in.Org != "acme" || in.Resource != "octo/docs" || in.Action != "github_read_pr" {
		return errWatchEnded
	}
	if in.Text != "" {
		h.messages = append(h.messages, in.Text)
	}
	return nil
}
func TestWatchPR(t *testing.T) {
	h := &watchHost{}
	pat, _ := h.Seal("secret")
	h.record = install{PAT: pat, Account: "octo"}
	state, merge, ci := "OPEN", "CLEAN", "SUCCESS"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user/repos":
			fmt.Fprint(w, `[{"full_name":"octo/docs"}]`)
		case "/graphql":
			if state == "missing" {
				fmt.Fprint(w, `{"errors":[{"type":"NOT_FOUND","path":["repository","pullRequest"]}]}`)
				return
			}
			fmt.Fprintf(w, `{"data":{"repository":{"nameWithOwner":"octo/docs","pullRequest":{"id":"node","state":%q,"headRefOid":"abc","mergeStateStatus":%q,"mergeable":"MERGEABLE","title":"untrusted","commits":{"nodes":[{"commit":{"oid":"abc","statusCheckRollup":{"state":%q}}}]}}}}}`, state, merge, ci)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	defer srv.Close()
	e := &Ext{host: h, base: srv.URL}
	ctx := t.Context()
	caller := extensionapi.Caller{Org: "acme", Machine: "agent-ops", ReplyTo: subscriber, FollowUpRef: "ref"}
	subscribe := func(c extensionapi.Caller) error {
		_, err := e.CallTool(ctx, c, watchTool, json.RawMessage(`{"repo":"octo/docs","pr":42}`))
		return err
	}
	for _, bad := range []func(*extensionapi.Caller){func(c *extensionapi.Caller) { c.Mod = "reader" }, func(c *extensionapi.Caller) { c.FollowUpRef = "" }, func(c *extensionapi.Caller) { c.ReplyTo = "agent-other/pi-12345678" }} {
		c := caller
		bad(&c)
		if subscribe(c) == nil {
			t.Fatal("unauthorized subscription")
		}
	}
	for range 2 {
		if err := subscribe(caller); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.st.Watches) != 1 {
		t.Fatal("duplicate watch")
	}
	check := func(n int, reason string) {
		t.Helper()
		for i := range h.st.Watches {
			h.st.Watches[i].Next = time.Time{}
		}
		e.scan(ctx)
		if n > 0 && len(h.st.Watches) != 0 {
			t.Fatal("watch not removed")
		}
		if len(h.messages) != n || n > 0 && (!strings.Contains(h.messages[n-1], reason) || strings.Contains(h.messages[n-1], "untrusted")) {
			t.Fatalf("want %d %s, got %v", n, reason, h.messages)
		}
	}
	// Watches persisted before webhook support have no baseline. First
	// observation must not consume a watch that was already green.
	h.st.Watches[0].Head = ""
	h.st.Watches[0].Green = false
	check(0, "")
	if len(h.st.Watches) != 1 || !h.st.Watches[0].Green {
		t.Fatal("legacy watch lost")
	}
	before := h.calls
	e.scan(ctx)
	if h.calls != before {
		t.Fatal("early PAT read")
	}

	merge = "DIRTY"
	check(1, "merge conflict")
	check(1, "")
	merge = "CLEAN"
	ci = "FAILURE"
	mustSubscribe := func() {
		t.Helper()
		if err := subscribe(caller); err != nil {
			t.Fatal(err)
		}
	}
	mustSubscribe()
	check(2, "CI failed")
	merge = "BEHIND"
	mustSubscribe()
	check(3, "behind base")
	for _, deny := range []string{watchTool, "github_read_pr"} {
		mustSubscribe()
		h.deny = deny
		check(3, "")
		if subscribe(caller) == nil {
			t.Fatal("revoked grant accepted")
		}
		h.deny = ""
	}
	mustSubscribe()
	h.replacement = true
	check(3, "")
	h.replacement = false
	mustSubscribe()
	h.revokeAt = h.calls + 2 // first grant check after the GitHub response
	check(3, "")
	for _, end := range []string{"CLOSED", "missing"} {
		mustSubscribe()
		state = end
		check(3, "")
		state = "OPEN"
	}
	mustSubscribe()
	stale := h.st.Watches[0]
	state = "MERGED"
	e = &Ext{host: h, base: srv.URL} // fresh instance reloads the saved subscription
	check(4, "merged.")
	e.poll(ctx, "acme", stale)
	if len(h.messages) != 4 {
		t.Fatal("duplicate notification from stale replica")
	}
}

func (h *watchHost) Get(name, org string, v any) (bool, error) {
	if name != watchStore {
		return h.memoryHost.Get(name, org, v)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	*v.(*subscriptions) = h.st
	return true, nil
}
