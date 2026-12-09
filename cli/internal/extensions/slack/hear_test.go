package slack

import "testing"

// A message asks a bot by name only when it opens with the name, all of it and nothing more, and goes on to
// ask the bot something. Naming the bot, quoting someone, or a name that only looks like it is not asking.
func TestAMessageAsksABotByNameOnlyWhenItOpensByAskingIt(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		asks       bool
	}{
		{"context-drop", "context-drop can you see this", true},
		{"context-drop", "Context Drop, could you check the deploy?", true},
		{"context-drop", "context_drop: please look", true},
		{"context-drop", "  @context-drop do u see this", true},
		{"context-drop", "hey context-drop are you there", true},
		{"context-drop", "Hi, context-drop, can you see this", true},
		{"Context Drop", "context-drop can you see this", true},
		{"Ops Bot", "ops   bot will you rerun it", true},

		{"context-drop", "Context Drop is down", false},
		{"context-drop", "context-drop: down again", false},
		{"context-drop", "context-drop, the deploy", false},
		{"context-drop", "context-drop can be flaky", false},
		{"context-drop", "context-drop please", false},
		{"context-drop", "context-drop", false},
		{"context-drop", "context-dropper can you see this", false},
		{"context-drop", "context-drop-v2 can you see this", false},
		{"context-drop", "context-drop's queue, can you see it", false},
		{"context-drop", "contextdrop can you see this", false},
		{"context-drop", "context can you see this", false},
		{"context-drop", "&gt; context-drop can you see this", false},
		{"context-drop", "\"context-drop can you see this\"", false},
		{"context-drop", "I asked context-drop can you see this", false},
		{"context-drop", "hey there context-drop can you see this", false},
		{"context-drop", "\u0441ontext-drop can you see this", false}, // a Cyrillic es, U+0441
		{"context-drop", "\u212aontext-drop can you see this", false}, // nor the Kelvin sign, U+212A, for K
		{"Kit", "\u212ait can you see this", false},                   // nor for a name that opens with k
		{"Al", "al can you see this", false},                          // too short to tell from a sentence
		{"", "can you see this", false},
	} {
		if got := asksByName(tc.text, tc.name); got != tc.asks {
			t.Errorf("asksByName(%q, %q) = %v, want %v", tc.text, tc.name, got, tc.asks)
		}
	}
}
