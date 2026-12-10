package mods

import "testing"

func TestCheckAllowsOnlyNamedCapabilities(t *testing.T) {
	for _, can := range [][]string{nil, {"list", "read", "send", "call", "kv", "github:read", "github:write"}} {
		if err := check(Meta{Name: "ok", Can: can}); err != nil {
			t.Errorf("can %v: %v", can, err)
		}
	}
	for _, bad := range []Meta{
		{Name: "Bad Name"},
		{Name: "m", Can: []string{"github"}},
		{Name: "m", Can: []string{"net:api.github.com"}},
		{Name: "m", Can: []string{"secret:token"}},
		{Name: "m", Can: []string{"ask"}},
	} {
		if err := check(bad); err == nil {
			t.Errorf("%+v was allowed", bad)
		}
	}
}

func TestCheckRefusesAModNamedAfterAHarness(t *testing.T) {
	for _, name := range Reserved {
		if err := check(Meta{Name: name}); err == nil {
			t.Errorf("a mod named %s was allowed; `cdrop %s` starts that agent", name, name)
		}
	}
	if err := check(Meta{Name: "claude-review"}); err != nil {
		t.Errorf("claude-review: %v", err)
	}
}
