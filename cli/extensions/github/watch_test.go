package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extension"
)

const subscriber = "agent-ops/pi-12345678"

type watchHost struct {
	memoryHost
	deny     string
	busy     bool
	messages []string
}

func (h *watchHost) Each(_ string, f func(string, json.RawMessage) error) error {
	b, err := json.Marshal(h.record)
	if err != nil {
		return err
	}
	return f("acme", b)
}
func (h *watchHost) AgentRepoScope(org, machine, host, tool string) ([]string, error) {
	if org != "acme" || machine != "agent-ops" || host != "fingerprint" || tool != watchTool {
		return nil, nil
	}
	return []string{"octo/docs"}, nil
}
func (h *watchHost) SessionRepoScope(org, agent, tool string) ([]string, error) {
	if h.busy {
		return nil, fmt.Errorf("turn unavailable")
	}
	if org != "acme" || agent != subscriber || tool == h.deny {
		return nil, nil
	}
	return []string{"octo/docs"}, nil
}
func (h *watchHost) Deliver(_ context.Context, org, agent, text, from string) *extension.Error {
	if org != "acme" || agent != subscriber || from != Name {
		panic("incorrect recipient")
	}
	h.messages = append(h.messages, text)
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
	caller := extension.Caller{Org: "acme", Machine: "agent-ops", ReplyTo: subscriber, OriginHost: "fingerprint"}
	subscribe := func(c extension.Caller) error {
		_, err := e.CallTool(ctx, c, watchTool, json.RawMessage(`{"repo":"octo/docs","pr":42}`))
		return err
	}
	for _, bad := range []func(*extension.Caller){func(c *extension.Caller) { c.Mod = "reader" }, func(c *extension.Caller) { c.OriginHost = "invalid" }, func(c *extension.Caller) { c.ReplyTo = "agent-other/pi-12345678" }} {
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
	if len(h.record.Watches) != 1 {
		t.Fatal("duplicate watch")
	}
	check := func(n int, reason string) {
		t.Helper()
		e.scan(ctx)
		if len(h.messages) != n || n > 0 && (!strings.Contains(h.messages[n-1], reason) || strings.Contains(h.messages[n-1], "untrusted")) {
			t.Fatalf("want %d %s, got %v", n, reason, h.messages)
		}
	}
	check(0, "")
	merge = "DIRTY"
	h.busy = true
	check(0, "")
	h.busy = false
	check(1, "merge conflict")
	e = &Ext{host: h, base: srv.URL}
	check(1, "merge conflict")
	ci = "FAILURE"
	check(2, "CI failed")
	check(2, "CI failed")
	ci = "PENDING"
	check(2, "")
	ci = "FAILURE"
	check(2, "")
	merge = "BEHIND"
	check(3, "behind base")
	state = "MERGED"
	check(3, "")
	if len(h.record.Watches) != 0 {
		t.Fatal("watch survived merge")
	}
	state = "OPEN"
	if err := subscribe(caller); err != nil {
		t.Fatal(err)
	}
	h.deny = "github_read_pr"
	check(3, "")
	if len(h.record.Watches) != 0 {
		t.Fatal("watch survived revocation")
	}
	h.deny = ""
	if err := subscribe(caller); err != nil {
		t.Fatal(err)
	}
	state = "missing"
	check(3, "")
	if len(h.record.Watches) != 0 {
		t.Fatal("watch survived missing PR")
	}
}
