package hires

import (
	"encoding/json"
	"strings"

	"contextdrop.dev/context-drop/modkit"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	harness "contextdrop.dev/context-drop/mods/harnesses/api"
	"contextdrop.dev/context-drop/mods/hires/api"
)

func MachineTool(name string) bool {
	return name == agents.HireStart || name == agents.HireRead || name == agents.HireStop
}
func machineTarget(method, target string) (agents.HireAction, bool) {
	machine, item, ok := strings.Cut(target, "/")
	a := agents.HireAction{Machine: machine}
	if !ok || !strings.HasPrefix(machine, "machine:") || !uuid.MatchString(strings.TrimPrefix(machine, "machine:")) {
		return a, false
	}
	if method == agents.HireStart {
		h, ok := harness.Lookup(item)
		a.Kind = item
		return a, ok && h.Kind == item
	}
	a.Agent = item
	return a, strings.HasPrefix(item, "agent:") && uuid.MatchString(strings.TrimPrefix(item, "agent:"))
}
func machineCall(c modkit.Context, in api.ToolInput, owner string) (api.Observation, string, error) {
	a, ok := machineTarget(in.Method, in.Target)
	if !ok || owner == "" {
		return api.Observation{}, "", invalid("owner machine required")
	}
	a.Owner, a.Prompt = owner, in.Text
	out, err := modkit.Invoke[agents.Snapshot](c, in.Method, a)
	if err != nil {
		return api.Observation{}, "", err
	}
	raw, err := json.Marshal(out)
	return api.Observation{Status: out.Agent.State, Text: string(raw)}, out.Agent.ID, err
}
