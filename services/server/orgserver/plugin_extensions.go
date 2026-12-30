package orgserver

import (
	"context"
	"encoding/json"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/plugin"
	"contextdrop.dev/context-drop/extensions/sdk"
)

var extensionsPlugin = plugin.New("extensions", "Extensions").Fill("console.navigation", "connections")

type catalogInput struct {
	server   *Server
	audience sdk.ToolAudience
}

var extensionCatalog = plugin.Bind(extensionsPlugin, plugin.Action{
	ID: "catalog",
}, func(ctx context.Context, call plugin.Call, in catalogInput) (agentapi.ExtensionCatalog, error) {
	in.server.syncOrgExtensions(call.Org)
	return in.server.extensionCatalog(ctx, call.Org, in.audience), nil
})

// Keep the authenticated caller and the binding approved by mayCall outside the
// tool arguments. A registry refresh must not swap in a different binding.
type extensionCallInput struct {
	caller sdk.Caller
	bound  sdk.BoundTool
	args   json.RawMessage
}

var extensionCall = plugin.Bind(extensionsPlugin, plugin.Action{
	ID: "call", Event: "called",
}, func(ctx context.Context, call plugin.Call, in extensionCallInput) (string, error) {
	in.caller.Org = call.Org
	return in.bound.Binding.CallTool(ctx, in.caller, in.bound.Tool.Name, in.args)
})
