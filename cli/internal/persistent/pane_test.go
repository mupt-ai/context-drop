package persistent

import "testing"

func TestPaneToolsHaveIndependentGrantsAndReplay(t *testing.T) {
	c := persistent{Denied: []string{"start_agent", "stop_agent", "peek_pane"}}
	if !c.has("send_keys") || c.has("peek_pane") || !(&Ext{}).toolCaller("acme", c).Starts {
		t.Fatal("keys-only grant")
	}
	if !isSafe("peek_pane") || isSafe("send_keys") {
		t.Fatal("wrong crash replay policy")
	}
	for _, n := range []string{"peek_pane", "send_keys"} {
		if toolDefs[n].Schema == nil {
			t.Fatal(n)
		}
	}
}
