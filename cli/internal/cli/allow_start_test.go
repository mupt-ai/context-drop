package cli

import (
	"slices"
	"testing"

	"contextdrop.dev/context-drop/internal/pool"
)

func TestAllowStartIsOffByDefaultAndSurvivesTheServiceArgs(t *testing.T) {
	if args, _ := (shareFlags{accept: pool.AcceptOrg}).daemonArgs(); slices.Contains(args, "--allow-start") {
		t.Fatalf("default daemon args %q allow starting agents", args)
	}
	f := shareFlags{accept: pool.AcceptMine, allowStart: true}
	args, err := f.daemonArgs()
	if err != nil {
		t.Fatal(err)
	}
	if back := shareFromArgs(args); !back.allowStart || back.acceptance() != pool.AcceptMine {
		t.Fatalf("args %q read back as %+v", args, back)
	}
	if err := (shareFlags{accept: pool.AcceptNone, allowStart: true}).check(); err == nil {
		t.Fatal("--allow-start with --accept none was taken")
	}
}
