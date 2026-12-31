package machines

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/modkit"
)

const deviceID = "00000000-0000-4000-8000-000000000001"

// An unexpected storage invocation fails through the nil embedded context.
type caller struct {
	modkit.Context
	identity modkit.Identity
}

func (c caller) Caller() modkit.Identity { return c.identity }

func TestRejectedBeforeStorage(t *testing.T) {
	d, err := modkit.Define(Mod())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, method, input, code string }{
		{"person:ada", "register", `{"name":"  "}`, "invalid_input"},
		{"person:ada", "rename", `{"name":"a\u0000b"}`, "invalid_input"},
		{"person:ada", "get", `{"id":"invalid"}`, "invalid_input"},
		{"person:ada", "revoke", `{"id":"invalid"}`, "invalid_input"},
		{"person:ada", "list", `{"after":"invalid"}`, "invalid_input"},
		{"person:ada", "list", `{"limit":0}`, "invalid_input"},
		{"person:ada", "list", `{"limit":101}`, "invalid_input"},
		{"person:ada", "heartbeat", `{}`, "denied"},
		{"machine:" + deviceID, "register", `{"name":"desk"}`, "denied"},
		{"machine:" + deviceID, "list", `{}`, "denied"},
		{"machine:invalid", "heartbeat", `{}`, "denied"},
		{"person:", "list", `{}`, "denied"},
		{"person:a:b", "list", `{}`, "denied"},
		{"key:ada", "list", `{}`, "denied"},
		{"agent:ada", "register", `{"name":"desk"}`, "denied"},
	} {
		ctx := caller{identity: modkit.Identity{ID: tc.id}}
		_, err := d.Methods[tc.method].Run(ctx, json.RawMessage(tc.input))
		var e *modkit.Error
		if !errors.As(err, &e) || e.Code != tc.code {
			t.Errorf("%s %s %s: want %s, got %v", tc.id, tc.method, tc.input, tc.code, err)
		}
	}
	if principal(caller{identity: modkit.Identity{ID: "person:ada", Provider: true}}, "person") != "" {
		t.Fatal("provider accepted as person")
	}
}

func TestDeviceRequiresVerifiedOwner(t *testing.T) {
	ctx := caller{identity: modkit.Identity{ID: "machine:" + deviceID}}
	for _, tc := range []struct {
		owner string
		err   error
	}{
		{"", nil}, {"person:ada", nil}, {"a b", nil}, {"ada", errors.New("lookup failed")},
	} {
		d := ModWithConfig(Config{OwnerForMachine: func(context.Context, string) (string, error) {
			return tc.owner, tc.err
		}})
		_, err := d.Methods["register"].Run(ctx, json.RawMessage(`{"name":"desk"}`))
		var e *modkit.Error
		if !errors.As(err, &e) || e.Code != "denied" {
			t.Errorf("%+v: got %v", tc, err)
		}
	}
}

func TestNameBytes(t *testing.T) {
	name := strings.Repeat("é", 128)
	if got, err := normalize("  " + name + " "); err != nil || got != name {
		t.Fatal(got, err)
	}
	if _, err := normalize(name + "a"); err == nil {
		t.Fatal("accepted more than 256 bytes")
	}
}
