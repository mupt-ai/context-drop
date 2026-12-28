package hires

import (
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/requiretest"
)

// What an org tells a hire comes after what it is given, and says who told it.
func TestAHiresPromptIsAddedToItsSystemPrompt(t *testing.T) {
	plain := systemPrompt("acme", hire{Name: "ops"}, false)
	requiretest.That(t, !strings.Contains(plain, "told you"), "an agent with no prompt was given a section for one:\n%s", plain)
	org := systemPrompt("acme", hire{Name: "ops", Prompt: "Be brief."}, false)
	if !strings.HasPrefix(org, plain) || !strings.Contains(org, "Be brief.") {
		t.Fatalf("org prompt not added after the base prompt:\n%s", org)
	}
	own := systemPrompt("acme", hire{Name: "sam", Permissions: hireapi.Permissions{CreatorEdits: true}, OwnerName: "Sam", Prompt: "Page me."}, false)
	requiretest.Contains(t, own, "Sam")
	requiretest.Contains(t, own, "agent-sam")
	requiretest.Contains(t, plain, "agent-ops")
}
