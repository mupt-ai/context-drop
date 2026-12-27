package pool

import (
	"testing"
)

// A send target goes to a person only when it can be nobody else: never an agent's ID, a session's, or a place an
// extension knows.
func TestOnlyWhatNamesNoAgentOrPlaceMayBeAPerson(t *testing.T) {
	for target, want := range map[string]bool{
		"Avyay": true, "Ada Lovelace": true, "ada@example.com": true,
		"cc-1a2b3c4d": false, "laptop/cc-1a2b3c4d": false, "devbox/cc-12": false, "agent-ops": false, "#deploys": false, "@alex": false, "slack:C0123/1.2": false, "": false,
	} {
		if got := MayBePerson(target); got != want {
			t.Errorf("MayBePerson(%q) = %v, want %v", target, got, want)
		}
	}
}
