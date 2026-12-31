package people

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/modkit"
)

func TestRejectInvalidProfilesBeforeStorage(t *testing.T) {
	d, err := modkit.Define(Mod())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, input string }{
		{"create", `{"name":" \n "}`},
		{"create", `{"name":"a\u0000b"}`},
		{"create", `{"name":"Ada","email":"not an address"}`},
		{"create", `{"name":"Ada","avatar_url":"file:///avatar"}`},
		{"update", `{"id":"00000000-0000-0000-0000-000000000001","name":" "}`},
		{"update", `{"id":"00000000-0000-0000-0000-000000000001"}`},
		{"delete", `{"id":"x"}`},
		{"list", `{"after":"x"}`},
		{"list", `{"limit":0}`},
		{"list", `{"limit":101}`},
	} {
		_, err := d.Methods[tc.method].Run(nil, json.RawMessage(tc.input))
		var e *modkit.Error
		if !errors.As(err, &e) || e.Code != "invalid_input" {
			t.Errorf("%s %s: %v", tc.method, tc.input, err)
		}
	}
}

func TestProfileBounds(t *testing.T) {
	in := Create{Name: strings.Repeat("a", 257)}
	if err := normalize(&in.Name, nil, nil); err == nil {
		t.Fatal("oversized name accepted")
	}
	in = Create{Name: "  李  ", Email: " A@Example.org ", AvatarURL: " https://example.org/avatar "}
	if err := normalize(&in.Name, &in.Email, &in.AvatarURL); err != nil || in.Name != "李" || in.Email != "a@example.org" || in.AvatarURL != "https://example.org/avatar" {
		t.Fatal(in, err)
	}
}
