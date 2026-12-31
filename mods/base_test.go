package mods

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

func TestBaseDiscovery(t *testing.T) {
	seen := map[string]bool{}
	for _, d := range Discover() {
		if ValidName(d.Name) || seen[d.Name] || d.Description == "" || !json.Valid(d.Input) || !json.Valid(d.Output) {
			t.Fatalf("bad definition %+v", d)
		}
		seen[d.Name] = true
	}
	for _, name := range []string{"list", "read", "ask", "send", "reply"} {
		if !seen[BasePrefix+name] {
			t.Fatal(name)
		}
	}
}

func TestBaseReplyComposesSend(t *testing.T) {
	calls := 0
	base := Base{Deliver: func(ctx context.Context, d Delivery) (agentapi.SendResponse, error) {
		calls++
		if d.ReplyID != "original" || d.To != "" || d.Text != "answer" || d.Agent != "" || d.Report != "" {
			t.Fatalf("bad route %+v", d)
		}
		return agentapi.SendResponse{Results: []agentapi.SendResult{{ID: "resolved-by-host"}}}, nil
	}}
	input := json.RawMessage(`{"id":"original","to":"elsewhere","agent":"other","text":"answer","depth":0}`)
	if _, err := base.Call(t.Context(), "base:reply", input, MaxDepth); err == nil || !strings.Contains(err.Error(), "deep") {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("depth limit reached delivery")
	}
	out, err := base.Call(t.Context(), "base:reply", input, MaxDepth-1)
	if err != nil || calls != 1 || out.(agentapi.SendResponse).Results[0].ID != "resolved-by-host" {
		t.Fatal(out, err, calls)
	}
}

func TestBaseRejectsInvalidCallsBeforeDelivery(t *testing.T) {
	base := Base{Deliver: func(context.Context, Delivery) (agentapi.SendResponse, error) {
		t.Fatal("unexpected delivery")
		return agentapi.SendResponse{}, nil
	}}
	for _, input := range []string{`{}`, `{"to":"report:bad"}`, `{"to":"x","target":{"all":true}}`, `{"to":42}`} {
		if _, err := base.Call(t.Context(), "base:send", json.RawMessage(input), 0); err == nil {
			t.Fatal(input)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := base.Call(ctx, "base:send", json.RawMessage(`{"to":"x"}`), 0); err != context.Canceled {
		t.Fatal(err)
	}
}
