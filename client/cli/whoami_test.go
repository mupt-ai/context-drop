package cli

import (
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// whoami prints MACHINE/SESSION from inside an agent's session, and MACHINE alone outside one.
func TestWhoamiIsTheAgentOrTheMachine(t *testing.T) {
	h := newCoordHost(t)
	original := membership
	t.Cleanup(func() { membership = original })
	membership = func() (agentapi.Membership, error) { return agentapi.Membership{Org: "acme", Machine: "laptop"}, nil }

	stdout, _, err := executeRoot(t, "whoami")
	if err != nil || stdout != "laptop/"+h.a+"\n" {
		t.Fatalf("in an agent: whoami = %q, %v; want laptop/%s", stdout, err, h.a)
	}

	selfPID = func() int { return 999 } // a shell no agent runs
	stdout, _, err = executeRoot(t, "whoami")
	if err != nil || stdout != "laptop\n" {
		t.Fatalf("outside an agent: whoami = %q, %v; want laptop", stdout, err)
	}
}

// Before this machine joins an org, MACHINE is the name setup would give it.
func TestWhoamiBeforeJoiningIsTheHostsName(t *testing.T) {
	newCoordHost(t)
	original := membership
	t.Cleanup(func() { membership = original })
	membership = func() (agentapi.Membership, error) { return agentapi.Membership{}, agentapi.ErrNotJoined }
	selfPID = func() int { return 999 }

	stdout, _, err := executeRoot(t, "whoami")
	if name, ok := strings.CutSuffix(stdout, "\n"); err != nil || !ok || !agentapi.ValidMachineName(name) {
		t.Fatalf("whoami = %q, %v; want a machine name", stdout, err)
	}
}
