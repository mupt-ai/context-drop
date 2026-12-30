package hires

import (
	"testing"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

func TestTriggerRechecksGrantAtEnqueue(t *testing.T) {
	c := hire{Triggers: map[string]bool{"code/red": true}, Repos: []string{"team/docs"}}
	o := &agentapi.Origin{Trigger: &sdk.ToolSpec{Name: "read_pr", RequiresRepos: true}, Message: &sdk.MessageDetails{Source: "code", Sender: "red", Channel: "team/private", ID: "1"}}
	if c.acceptTrigger(o) == nil {
		t.Fatal("outside repo")
	}
	o.Message.Channel = "team/docs"
	c.Denied = []string{"read_pr"}
	if c.acceptTrigger(o) == nil {
		t.Fatal("revoked read")
	}
	c.Denied = nil
	if err := c.acceptTrigger(o); err != nil {
		t.Fatal(err)
	}
	c.Triggers = nil
	o.Message.ID = "2"
	if c.acceptTrigger(o) == nil {
		t.Fatal("unsubscribed")
	}
}
