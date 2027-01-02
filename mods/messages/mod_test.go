package messages

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/messages/api"
)

// No storage invoker is provided. Invalid calls must stop before dispatch.
type testContext struct {
	modkit.Context
	caller modkit.Identity
}

func (c testContext) Caller() modkit.Identity  { return c.caller }
func (c testContext) Invoker() modkit.Identity { return c.caller }
func (c testContext) Self() modkit.Identity {
	return modkit.Identity{ID: api.Name, Provider: true, Namespace: "org"}
}

func TestInputBounds(t *testing.T) {
	d, err := modkit.Define(Mod())
	if err != nil {
		t.Fatal(err)
	}
	ctx := testContext{caller: modkit.Identity{Namespace: "org", ID: "agent:a"}}
	for _, tc := range []struct{ method, input string }{
		{"send", `{"to":"person:p","body":"  \n"}`},
		{"send", `{"to":"person:p","body":"a\u0000b"}`},
		{"send", `{"to":"group:team","body":"hello"}`},
		{"send", `{"to":"person:","body":"hello"}`},
		{"ask", `{"to":"agent:b","body":" \t"}`},
		{"ask", `{"to":"agent:b","body":"hi","max_replies":0}`},
		{"ask", `{"to":"agent:b","body":"hi","max_replies":17}`},
		{"reply", `{"id":"x","body":"hi"}`},
		{"reply", `{"id":"00000000-0000-0000-0000-000000000001","body":""}`},
		{"read", `{"id":"x"}`},
		{"send", `{"to":"person:p","body":"hi","attachments":[{"name":"../secret","data":"YQ=="}]}`},
		{"send", `{"to":"person:p","body":"hi","attachments":[{"name":"a\u202etxt","data":"YQ=="}]}`},
		{"send", `{"to":"person:p","body":"hi","attachments":[{"name":"a","data":""}]}`},
		{"send", `{"to":"person:p","body":"hi","attachments":[{"name":"a","data":"YQ==\n"}]}`},
		{"reply", `{"id":"00000000-0000-0000-0000-000000000001","body":"hi","attachments":[{"name":"a","data":"YR=="}]}`},
		{"download", `{"id":"00000000-0000-0000-0000-000000000001","index":-1}`},
		{"list", `{"after":"x"}`},
		{"list", `{"limit":0}`},
		{"inbox", `{"limit":17}`},
	} {
		_, err := d.Methods[tc.method].Run(ctx, json.RawMessage(tc.input))
		var e *modkit.Error
		if !errors.As(err, &e) || e.Code != "invalid_input" {
			t.Errorf("%s %s: %v", tc.method, tc.input, err)
		}
	}
	full := strings.Repeat("é", api.MaxBodyBytes/2)
	if validateBody(full, false) != nil || validateBody(full+"x", false) == nil {
		t.Error("expected a byte limit")
	}
}

func TestRejectInvalidExpansion(t *testing.T) {
	for _, ids := range [][]string{nil, {"agent:b", "group:nested"}, {"person:a", "bad id"}, make([]string, api.MaxRecipients+1)} {
		cfg := Config{Resolve: func(modkit.Context, string) ([]string, error) { return ids, nil }}
		if got, err := cfg.recipients(nil, "group:team"); err == nil || got != nil {
			t.Fatalf("accepted %v", ids)
		}
	}
}

func TestMailboxIdentity(t *testing.T) {
	for _, caller := range []modkit.Identity{
		{Namespace: "org", ID: "person:p", Provider: true},
		{Namespace: "other", ID: "agent:a"},
		{Namespace: "org", ID: "a"},
		{Namespace: "org", ID: "group:g"},
	} {
		if _, err := mailbox(testContext{caller: caller}); err == nil {
			t.Errorf("accepted %+v", caller)
		}
	}
}
