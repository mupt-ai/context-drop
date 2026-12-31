package agents

import (
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

func TestMakeIDIsStableAndAgentScoped(t *testing.T) {
	a := agentapi.MakeID(agentapi.Claude, "a1a82499-7882-4527-ab39-ff9522739499")
	if a != agentapi.MakeID(agentapi.Claude, "a1a82499-7882-4527-ab39-ff9522739499") {
		t.Fatal("same session produced different IDs")
	}
	if !strings.HasPrefix(a, "cc-") || len(a) != len("cc-")+8 {
		t.Fatalf("id = %q", a)
	}
	if a == agentapi.MakeID(agentapi.Codex, "a1a82499-7882-4527-ab39-ff9522739499") {
		t.Fatal("different agents must not share IDs")
	}
}

func TestResolve(t *testing.T) {
	idx := Index{Sessions: []Session{
		{ID: "cc-11111111", Agent: agentapi.Claude, NativeID: "abc-1", Name: "alpha"},
		{ID: "cc-11112222", Agent: agentapi.Claude, NativeID: "abd-2"},
		{ID: "cx-33333333", Agent: agentapi.Codex, NativeID: "zzz/child-9", Subagent: true},
	}}
	cases := map[string]string{
		"cc-11111111": "cc-11111111", // exact ID
		"abd-2":       "cc-11112222", // exact native ID
		"cx-3":        "cx-33333333", // ID prefix
		"child-9":     "cx-33333333", // subagent's own native ID
		"ALPHA":       "cc-11111111", // name
	}
	for target, want := range cases {
		got, err := idx.Resolve(target)
		if err != nil || got.ID != want {
			t.Errorf("Resolve(%q) = %q, %v; want %q", target, got.ID, err, want)
		}
	}
	if _, err := idx.Resolve("cc-1111"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous prefix err = %v", err)
	}
	if _, err := idx.Resolve("nope"); err == nil {
		t.Fatal("unknown target resolved")
	}
}

func TestKindOfASessionIDComesFromItsPrefix(t *testing.T) {
	for id, want := range map[string]string{"cc-1b09be6d": agentapi.Claude, "cx-00000001": agentapi.Codex, "pi-00000001": agentapi.Pi, "oc-00000001": agentapi.OpenCode, "zz-00000001": "", "": ""} {
		if got := agentapi.KindOf(id); got != want {
			t.Errorf("KindOf(%q) = %q, want %q", id, got, want)
		}
	}
}
