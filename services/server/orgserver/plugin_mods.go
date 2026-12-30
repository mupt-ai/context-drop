package orgserver

import (
	"context"
	"encoding/json"

	"contextdrop.dev/context-drop/core/plugin"
	"contextdrop.dev/context-drop/mods"
)

type modCallInput struct {
	client mods.ModsClient
	name   string
	input  json.RawMessage
	who    mods.Caller
	depth  int
}

var modsPlugin = plugin.New("mods", "Mods").Fill("console.navigation", "mods")

var modCall = plugin.Bind(modsPlugin, plugin.Action{ID: "call", Event: "called"}, func(ctx context.Context, call plugin.Call, in modCallInput) (json.RawMessage, error) {
	return in.client.Call(ctx, call.Org, in.name, in.input, in.who, in.depth)
})

// runMod takes the org, caller and nested grant restrictions from the
// authorized request. Only name and input come from the caller.
func (s *Server) runMod(ctx context.Context, org, name string, input json.RawMessage, who mods.Caller, depth int) (json.RawMessage, error) {
	// An agent name is supplied by the machine. Attribute the action to the
	// authenticated machine while preserving the agent for the sandbox.
	actor := who.Machine
	switch who.Kind {
	case "mod":
		actor = "mod " + who.Mod
	case kindPerson:
		actor = who.Person
	}
	return modCall.Run(ctx, s.installedHost(org, actor, "mod."+name, "run"), modCallInput{
		client: s.Mods, name: name, input: input, who: who, depth: depth,
	})
}
