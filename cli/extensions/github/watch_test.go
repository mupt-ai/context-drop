package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
)

const subscriber = "agent-ops/pi-12345678"

type watchHost struct {
	memoryHost
	deny            string
	replacement     bool
	calls, revokeAt int
	messages        []string
}

func (h *watchHost) Address(org, agent string) (string, *extensionapi.Error) {
	if h.replacement || agent != subscriber {
		return "agent-ops/pi-99999999", nil
	}
	return agent, nil
}
func (h *watchHost) AgentRepoScope(org, machine, host, tool string) ([]string, error) {
	h.calls++
	if h.calls == h.revokeAt {
		return []string{"*"}, fmt.Errorf("grant unavailable")
	}
	if org != "acme" || machine != "agent-ops" || host != "fingerprint" || tool == h.deny {
		return nil, nil
	}
	return []string{"octo/docs"}, nil
}
func (h *watchHost) Deliver(_ context.Context, org, agent, text, from string) *extensionapi.Error {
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
	caller := extensionapi.Caller{Org: "acme", Machine: "agent-ops", ReplyTo: subscriber, OriginHost: "fingerprint"}
	subscribe := func(c extensionapi.Caller) error {
		_, err := e.CallTool(ctx, c, watchTool, json.RawMessage(`{"repo":"octo/docs","pr":42}`))
		return err
	}
	for _, bad := range []func(*extensionapi.Caller){func(c *extensionapi.Caller) { c.Mod = "reader" }, func(c *extensionapi.Caller) { c.OriginHost = "invalid" }, func(c *extensionapi.Caller) { c.ReplyTo = "agent-other/pi-12345678" }} {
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
	if len(e.watches) != 1 {
		t.Fatal("duplicate watch")
	}
	check := func(n int, reason string) {
		t.Helper()
		e.scan(ctx)
		if n > 0 && len(e.watches) != 0 {
			t.Fatal("watch not removed")
		}
		if len(h.messages) != n || n > 0 && (!strings.Contains(h.messages[n-1], reason) || strings.Contains(h.messages[n-1], "untrusted")) {
			t.Fatalf("want %d %s, got %v", n, reason, h.messages)
		}
	}
	check(0, "")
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
	h.revokeAt = h.calls + 3 // first grant check after the GitHub response
	check(3, "")
	for _, end := range []string{"MERGED", "missing"} {
		mustSubscribe()
		state = end
		check(3, "")
		state = "OPEN"
	}
}
