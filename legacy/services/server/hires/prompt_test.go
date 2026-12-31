package hires

import (
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// What an org tells a hire comes after what it is given, and says who told it.
func TestAHiresPromptIsAddedToItsSystemPrompt(t *testing.T) {
	plain := systemPrompt("acme", hire{Name: "ops"}, false)
	requiretest.That(t, !strings.Contains(plain, "told you"), "an agent with no prompt was given a section for one:\n%s", plain)
	org := systemPrompt("acme", hire{Name: "ops", Prompt: "Be brief."}, false)
	if !strings.HasPrefix(org, plain) || !strings.Contains(org, "Be brief.") {
		t.Fatalf("org prompt not added after the base prompt:\n%s", org)
	}
	requiretest.Contains(t, plain, "agent-ops")
	requiretest.Contains(t, plain, "\n\nYou coordinate work between people and agents. Pick the right agent for the task, give them the context they need, and check the result before reporting back.\n\n")
	for _, rule := range []string{"Answer people fast", "tell the person now", "No preamble"} {
		requiretest.That(t, !strings.Contains(plain, rule), "base prompt prescribes tone or update timing with %q", rule)
	}
}

func TestChannelReplyChoice(t *testing.T) {
	got := systemPrompt("acme", hire{Name: "ops"}, false)
	requiretest.Contains(t, got, "exact reply_to address from the current message's opening tag")
	requiretest.Contains(t, got, "channel_reply_to, reply_to is the suggested thread default")
	requiretest.Contains(t, got, "based on context and audience")
	requiretest.Contains(t, got, "Honor the sender's stated preference where authorized")
}
