package example_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	// Register the example extension via one blank import.
	_ "contextdrop.dev/context-drop/extensions/example"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/orgserver/orgtest"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestBlankImportRegistersAndServesExampleExtension(t *testing.T) {
	ctx := context.Background()
	built, err := extensionapi.BuildAll(ctx, extensionapi.BuildContext{})
	if err != nil {
		t.Fatalf("BuildAll: %v", err)
	}
	if !slices.ContainsFunc(built, func(e extensionapi.Extension) bool { return e.Name() == "example" }) {
		t.Fatalf("example extension not registered by blank import")
	}

	o := orgtest.NewOrg(t, built...)
	c := o.Join(&orgtest.FakeMachine{Name: "laptop"})

	// 1. Send to example:alerts.
	res, err := c.Send(ctx, pool.SendRequest{To: "example:alerts", Text: "deploy finished"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(res.Results) != 1 || res.Results[0].ID != "example:alerts" || res.Results[0].Error != nil {
		t.Fatalf("Send results = %+v", res.Results)
	}

	// 2. Call the extension's MCP tool.
	var toolRes struct {
		Text string `json:"text"`
	}
	if err := c.Post(ctx, "extensions/tools/example_last/call", json.RawMessage(`{}`), &toolRes); err != nil {
		t.Fatalf("extensions/tools/example_last/call: %v", err)
	}
	if toolRes.Text != "example:alerts: deploy finished" {
		t.Fatalf("tool text = %q, want %q", toolRes.Text, "example:alerts: deploy finished")
	}

	// 3. Call the extension's generic method endpoint (used by cd.ext("example").call("last")).
	var methodRes struct {
		LastTarget string `json:"last_target"`
		LastText   string `json:"last_text"`
	}
	if err := c.Post(ctx, "ext/example/last", map[string]any{}, &methodRes); err != nil {
		t.Fatalf("ext/example/last: %v", err)
	}
	if methodRes.LastTarget != "example:alerts" || methodRes.LastText != "deploy finished" {
		t.Fatalf("method result = %+v", methodRes)
	}

	// 4. Invoke the declarative CLI command.
	var cmdRes extensionapi.CommandResponse
	if err := c.Post(ctx, "extensions/example/command", extensionapi.CommandRequest{
		Command: []string{"ping"},
		Flags:   map[string]any{"text": "from-test"},
	}, &cmdRes); err != nil {
		t.Fatalf("extensions/example/command: %v", err)
	}
	if len(cmdRes.Steps) != 1 || cmdRes.Steps[0].Text != "pong: from-test" {
		t.Fatalf("command steps = %+v", cmdRes.Steps)
	}
}
