package cli

import (
	"slices"
	"testing"
)

// Letting a persistent agent start agents here adds it to the daemon's list and keeps the machine's other
// choices; a list that already lets it in, by name or as anyone in the org, is left alone, and taking it
// back leaves whoever else was on it.
func TestLettingAStarterInKeepsTheMachinesOtherChoices(t *testing.T) {
	newFakeMachine(t, "darwin")
	if changed, err := letStart("agent-ops", true); err == nil || changed {
		t.Fatalf("with no daemon installed: changed %v, %v, want it refused", changed, err)
	}
	if _, err := installService([]string{"--share-all", "--accept", "mine", "--allow-start", "mine"}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		who     string
		on      bool
		changed bool
		args    string
		lets    bool
	}{
		{"agent-ops", true, true, "--share-all --accept mine --allow-start mine,agent-ops", true},
		{"agent-ops", true, false, "--share-all --accept mine --allow-start mine,agent-ops", true},
		{"agent-ops", false, true, "--share-all --accept mine --allow-start mine", false},
		{"agent-ops", false, false, "--share-all --accept mine --allow-start mine", false},
	} {
		changed, err := letStart(step.who, step.on)
		if err != nil || changed != step.changed {
			t.Fatalf("letStart(%s, %v) = %v, %v, want changed %v", step.who, step.on, changed, err, step.changed)
		}
		if got := daemonArgsIn(t); got != step.args {
			t.Fatalf("after letStart(%s, %v) the daemon runs with %q, want %q", step.who, step.on, got, step.args)
		}
		if who, ok := starters(); !ok || slices.Contains(who, step.who) != step.lets {
			t.Fatalf("after letStart(%s, %v) the machine's list is %v (installed %v)", step.who, step.on, who, ok)
		}
	}
	// Anyone in the org already takes it in.
	if _, err := installService([]string{"--allow-start", "org"}); err != nil {
		t.Fatal(err)
	}
	if changed, err := letStart("agent-ops", true); err != nil || changed || daemonArgsIn(t) != "--allow-start org" {
		t.Fatalf("on a machine that lets the org: changed %v, %v, args %q", changed, err, daemonArgsIn(t))
	}
}
