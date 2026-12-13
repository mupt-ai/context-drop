// Package example is a minimal compiled-in Context Drop extension.
//
// Add it to any server binary (including one in an external Go module) with a
// single blank import alongside contextdrop.dev/context-drop/server:
//
//	package main
//
//	import (
//		_ "contextdrop.dev/context-drop/extensions/example"
//
//		"contextdrop.dev/context-drop/server"
//	)
//
//	func main() {
//		server.Main()
//	}
package example

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
)

func init() {
	extensionapi.Register("example", func(_ context.Context, _ extensionapi.BuildContext) (extensionapi.Extension, error) {
		return &Ext{}, nil
	})
}

type state struct {
	LastTarget string `json:"last_target,omitempty"`
	LastText   string `json:"last_text,omitempty"`
}

// Ext implements a one-file compiled-in extension that owns "example:" send targets,
// exposes one MCP tool ("example_last"), one mod method ("last"), and one declarative
// CLI command ("cdrop example ping").
type Ext struct {
	host extensionapi.Host
}

func (e *Ext) Name() string { return "example" }

func (e *Ext) Owns(target string) bool { return strings.HasPrefix(target, "example:") }

func (e *Ext) Register(_ *http.ServeMux, h extensionapi.Host) error {
	e.host = h
	return nil
}

func (e *Ext) Manifest() extensionapi.Manifest {
	return extensionapi.Manifest{
		Name:        "example",
		Version:     "1.0.0",
		Title:       "Example",
		Description: "Minimal compiled-in extension demonstrating target routing, tools, mods, and CLI commands.",
		Targets: []extensionapi.TargetSpec{
			{Prefix: "example:", Example: "example:alerts", Description: "Example target"},
		},
		Tools: []extensionapi.ToolSpec{{
			Name:        "example_last",
			Description: "Return the last message sent to an example: target in this org.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			Method:      "last",
			Capability:  "example",
			Audience:    []extensionapi.ToolAudience{extensionapi.AudienceAgents, extensionapi.AudiencePersistent},
		}},
		Capabilities: []extensionapi.CapabilitySpec{{
			Name:        "example",
			Description: "Send to example: targets and read the last example message.",
		}},
		Commands: []extensionapi.CommandSpec{{
			Name:  "ping",
			Short: "Echo text through the example extension",
			Long:  "Send a ping to the example extension and print the response.",
			Flags: []extensionapi.FlagSpec{{
				Name:        "text",
				Type:        "string",
				Default:     "hello",
				Description: "Message to echo",
			}},
		}},
	}
}

func (e *Ext) Summary(_ context.Context, _ string) extensionapi.Summary {
	return extensionapi.Summary{
		Title:     "Example",
		Connected: true,
		Detail:    "Ready",
	}
}

func (e *Ext) Send(ctx context.Context, c extensionapi.Caller, target, text, _, _ string) (extensionapi.SendResult, *extensionapi.Error) {
	if !c.May("example") {
		return extensionapi.SendResult{}, extensionapi.Errorf("forbidden", "mod lacks capability example")
	}
	var st state
	if err := e.host.Update(ctx, "example", c.Org, &st, func() error {
		st.LastTarget = target
		st.LastText = text
		return nil
	}); err != nil {
		return extensionapi.SendResult{}, extensionapi.Errorf("failed", "%v", err)
	}
	return extensionapi.SendResult{ID: target}, nil
}

func (e *Ext) CallTool(_ context.Context, c extensionapi.Caller, tool string, _ json.RawMessage) (string, error) {
	if tool != "example_last" {
		return "", extensionapi.Errorf("not_found", "unknown tool %s", tool)
	}
	var st state
	if _, err := e.host.Get("example", c.Org, &st); err != nil {
		return "", err
	}
	if st.LastTarget == "" {
		return "no example messages yet", nil
	}
	return fmt.Sprintf("%s: %s", st.LastTarget, st.LastText), nil
}

func (e *Ext) HandleMethod(w http.ResponseWriter, _ *http.Request, c extensionapi.Caller, method string) bool {
	if method != "last" {
		return false
	}
	if !c.May("example") {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "mod lacks capability example")
		return true
	}
	var st state
	if _, err := e.host.Get("example", c.Org, &st); err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return true
	}
	extensionapi.WriteJSON(w, http.StatusOK, st)
	return true
}

func (e *Ext) HandleCommand(_ context.Context, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if len(req.Command) != 1 || req.Command[0] != "ping" {
		return extensionapi.CommandResponse{}, extensionapi.Errorf("not_found", "unknown command %v", req.Command)
	}
	text, _ := req.Flags["text"].(string)
	if text == "" {
		text = "hello"
	}
	return extensionapi.CommandResponse{
		Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepText, Text: "pong: " + text}},
		Done:  true,
	}, nil
}
