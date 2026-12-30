package mods

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCheckAllowsOnlyNamedCapabilities(t *testing.T) {
	allowed := append(append([]string{}, CoreCapabilities...), "chat", "tracker", "repo:read", "repo:write")
	for _, can := range [][]string{nil, {"list", "read", "send", "call", "kv", "repo:read", "repo:write"}} {
		if err := Check(Meta{Name: "ok", Can: can}, allowed); err != nil {
			t.Errorf("can %v: %v", can, err)
		}
	}
	for _, bad := range []Meta{
		{Name: "Bad Name"},
		{Name: "m", Can: []string{"repo"}},
		{Name: "m", Can: []string{"net:api.example.com"}},
		{Name: "m", Can: []string{"secret:token"}},
		{Name: "m", Can: []string{"ask"}},
	} {
		if err := Check(bad, allowed); err == nil {
			t.Errorf("%+v was allowed", bad)
		}
	}
	// With only CoreCapabilities (nil), extension capabilities are not allowed.
	if err := Check(Meta{Name: "m", Can: []string{"chat"}}, nil); err == nil {
		t.Error("chat was allowed without extension capabilities")
	}
}

func TestCheckRefusesAModNamedAfterAHarness(t *testing.T) {
	for _, name := range Reserved {
		if err := Check(Meta{Name: name}, nil); err == nil {
			t.Errorf("a mod named %s was allowed; `cdrop %s` starts that agent", name, name)
		}
	}
	if err := Check(Meta{Name: "claude-review"}, nil); err != nil {
		t.Errorf("claude-review: %v", err)
	}
}

func TestPanelValidation(t *testing.T) {
	m := Meta{Name: "briefing", Panel: &Panel{}, Input: json.RawMessage(`{"type":"object","required":[]}`)}
	for _, title := range []string{"", " ", " trailing ", "two\nlines", "two\u2028lines", strings.Repeat("界", 81)} {
		m.Panel.Title = title
		if Check(m, nil) == nil {
			t.Errorf("accepted panel title %q", title)
		}
	}
	m.Panel.Title = strings.Repeat("界", 80)
	if err := Check(m, nil); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{`{"type":"string"}`, `{"type":"object","required":["name"]}`} {
		m.Input = json.RawMessage(input)
		if Check(m, nil) == nil {
			t.Errorf("accepted panel input %s", input)
		}
	}
}
