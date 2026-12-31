package hires

import (
	"testing"

	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

func TestPaneToolsHaveIndependentGrantsAndReplay(t *testing.T) {
	c := hire{Denied: []string{"start_agent", "stop_agent", "peek_pane"}}
	requiretest.That(t, c.has("send_keys") && !c.has("peek_pane"), "keys-only grant")
	requiretest.That(t, isSafe("peek_pane") && !isSafe("send_keys"), "wrong crash replay policy")
	for _, n := range []string{"peek_pane", "send_keys"} {
		if toolDefs[n].Schema == nil {
			t.Fatal(n)
		}
	}
}
