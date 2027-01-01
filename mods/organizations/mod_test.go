package organizations

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/modkit"
)

const alice = "person:00000000-0000-0000-0000-000000000001"

func verified(modkit.Context) (string, error) { return "owner@example.org", nil }

type invocation struct {
	modkit.Context
	caller, via modkit.Identity
}

func (c invocation) Caller() modkit.Identity  { return c.caller }
func (c invocation) Invoker() modkit.Identity { return c.via }

func TestRequireDirectVerifiedOwner(t *testing.T) {
	owner := modkit.Identity{ID: alice}
	machine := modkit.Identity{ID: "machine:abc"}
	provider := modkit.Identity{ID: alice, Provider: true}
	for _, tc := range []struct {
		caller, via modkit.Identity
		resolve     func(modkit.Context) (string, error)
	}{
		{owner, provider, verified}, {provider, provider, verified}, {machine, machine, verified},
		{owner, owner, nil},
		{owner, owner, func(modkit.Context) (string, error) { return "owner@example.org", errors.New("private lookup failure") }},
		{owner, owner, func(modkit.Context) (string, error) { return "Name <other@example.org>", nil }},
	} {
		def := Mod(Config{DomainSuffix: "orgs.example.org", VerifiedEmail: tc.resolve})
		for method, input := range map[string]string{"list": "{}", "create": `{"slug":"acme"}`} {
			_, err := def.Methods[method].Run(invocation{caller: tc.caller, via: tc.via}, json.RawMessage(input))
			var e *modkit.Error
			if !errors.As(err, &e) || e.Code != "denied" || strings.Contains(err.Error(), "private") {
				t.Errorf("%s: got %v", method, err)
			}
		}
	}
}

func TestDNSBoundaries(t *testing.T) {
	for _, suffix := range []string{"", "example.org:443", "orgs.example.org/path", "example.org@localhost", "a..org", "127.0.0.1", strings.Repeat("a", 64) + ".org"} {
		if err := Mod(Config{DomainSuffix: suffix, VerifiedEmail: verified}).Start(context.Background()); err == nil {
			t.Errorf("accepted %q", suffix)
		}
	}
	owner := modkit.Identity{ID: alice}
	def := Mod(Config{DomainSuffix: "orgs.example.org", VerifiedEmail: verified})
	for _, s := range []string{"ab", "Acme", "xn--bcher-kva", "test-", "../abc", "org.example", "www", strings.Repeat("a", 33)} {
		input, _ := json.Marshal(Create{Slug: s})
		_, err := def.Methods["create"].Run(invocation{caller: owner, via: owner}, input)
		var e *modkit.Error
		if !errors.As(err, &e) || e.Code != "invalid_input" {
			t.Errorf("slug %q: %v", s, err)
		}
	}
}
