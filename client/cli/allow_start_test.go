package cli

import (
	"slices"
	"testing"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

func TestAllowStartIsNobodyByDefaultAndSurvivesTheServiceArgs(t *testing.T) {
	for _, f := range []shareFlags{{}, {allowStart: []string{"nobody"}}} {
		if args, _ := f.daemonArgs(); slices.Contains(args, "--allow-start") {
			t.Fatalf("daemon args %q for %q allow starting agents", args, f.allowStart)
		}
	}
	// Who may start agents does not depend on who may message them.
	f := shareFlags{accept: agentapi.AcceptNone, allowStart: []string{agentapi.StartMine, "u_ada", "devbox", "machine:nobody"}}
	args, err := f.daemonArgs()
	if err != nil {
		t.Fatal(err)
	}
	if back := shareFromArgs(args); !slices.Equal(back.starters(), f.allowStart) || back.acceptance() != agentapi.AcceptNone {
		t.Fatalf("args %q read back as %+v", args, back)
	}
	for _, bad := range [][]string{{"nobody", "devbox"}, {"Dev Box"}} {
		if err := (shareFlags{allowStart: bad}).check(); err == nil {
			t.Fatalf("--allow-start %q was taken", bad)
		}
	}
	if got := startersPhrase([]string{agentapi.StartMine, "u_ada", "machine:org"}, map[string]string{"u_ada": "Ada"}); got != "your machines, Ada and org" {
		t.Fatalf("phrase = %q", got)
	}
}
