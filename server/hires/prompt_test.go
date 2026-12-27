package hires

import (
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
)

// What an org tells a hire comes after what it is given, and says who told it.
func TestAHiresPromptIsAddedToItsSystemPrompt(t *testing.T) {
	plain := systemPrompt("acme", hire{Name: "ops"}, false)
	if strings.Contains(plain, "told you") {
		t.Fatalf("an agent with no prompt was given a section for one:\n%s", plain)
	}
	org := systemPrompt("acme", hire{Name: "ops", Prompt: "Be brief."}, false)
	if !strings.HasPrefix(org, plain) || !strings.Contains(org, "# What the org told you") || !strings.HasSuffix(org, "Be brief.\n") {
		t.Fatalf("org prompt not added after the base prompt:\n%s", org)
	}
	own := systemPrompt("acme", hire{Name: "sam", Permissions: hireapi.Permissions{CreatorEdits: true}, OwnerName: "Sam", Prompt: "Page me."}, false)
	if !strings.Contains(own, "# What Sam told you") {
		t.Fatalf("a personal agent's prompt does not say whose it is:\n%s", own)
	}
}

// A hire kept to some machines is told it still messages the org's other hires, unless
// it was not given message_agent.
func TestAHireKeptToSomeMachinesIsToldItMessagesTheHires(t *testing.T) {
	const peers = "The org's other hires: message_agent reaches them"
	kept := systemPrompt("acme", hire{Name: "qa", Machines: []string{"laptop"}}, false)
	if !strings.Contains(kept, "only the ones on the machines laptop") || !strings.Contains(kept, peers) {
		t.Fatalf("an agent kept to the laptop is not told it reaches the hires:\n%s", kept)
	}
	if mute := systemPrompt("acme", hire{Name: "qa", Machines: []string{"laptop"}, Denied: []string{"message_agent"}}, false); strings.Contains(mute, peers) {
		t.Fatalf("an agent without message_agent is told it reaches the hires:\n%s", mute)
	}
}

// A hire is told its own address, agent-NAME, so it can give it out and know it when it sees it.
func TestAHireKnowsItsAddress(t *testing.T) {
	for _, c := range []hire{{Name: "ops"}, {Name: "ops", Permissions: hireapi.Permissions{CreatorEdits: true}, OwnerName: "Sam"}} {
		if got := systemPrompt("acme", c, false); !strings.HasPrefix(got, "You are ops (agent-ops), ") {
			t.Fatalf("personal=%v: prompt does not open with the agent's address:\n%s", c.CreatorEdits, got)
		}
	}
}
