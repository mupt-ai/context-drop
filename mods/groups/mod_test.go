package groups

import (
	"errors"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/groups/api"
)

type local struct {
	modkit.Context
	id modkit.Identity
}

func (c local) Caller() modkit.Identity { return c.id }
func (local) Self() modkit.Identity {
	return modkit.Identity{Namespace: "org", ID: "groups", Provider: true}
}

func TestRejectBeforeStorage(t *testing.T) {
	d, err := modkit.Define(Mod())
	if err != nil {
		t.Fatal(err)
	}
	ctx := local{id: modkit.Identity{Namespace: "org", ID: "person:a"}}
	for _, tc := range []struct{ method, input string }{
		{"create", `{"name":" "}`},
		{"create", `{"name":"x\u0000"}`},
		{"create", `{"name":"` + strings.Repeat("a", 129) + `"}`},
		{"create", `{"name":"x","members":["group:nested"]}`},
		{"add", `{"id":"00000000-0000-0000-0000-000000000001","member":"other/person:a"}`},
		{"expand", `{"id":"bad"}`},
		{"list", `{"after":"bad"}`},
	} {
		_, err := d.Methods[tc.method].Run(ctx, []byte(tc.input))
		var e *modkit.Error
		if !errors.As(err, &e) || e.Code != "invalid_input" {
			t.Errorf("%s: %v", tc.method, err)
		}
	}
	for _, id := range []modkit.Identity{{Namespace: "other", ID: "person:a"}, {Namespace: "org", ID: "person:a", Provider: true}, {Namespace: "org", ID: "a"}} {
		_, err := list(local{id: id}, api.ListInput{})
		var e *modkit.Error
		if !errors.As(err, &e) || e.Code != "denied" {
			t.Errorf("%v: %v", id, err)
		}
	}
}
