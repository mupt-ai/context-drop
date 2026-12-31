package cli

import (
	"contextdrop.dev/context-drop/legacy/client/agents"
)

// piSteps: Pi asks before nothing, so it needs no permission. Pi reads MCP servers since 1.5: the server
// gives it Context Drop's tools, as it does every other harness, and the extension keeps the session
// findable and reachable by `send`.
func piSteps(pi, home, exe string) []harnessStep {
	cfg := mcpFile("pi", home)
	steps := []harnessStep{{
		Kind: "pi", Part: partTools, What: "MCP server in " + shortPath(cfg), Done: hasMCP("pi", home),
		apply: func() error { return runTool(pi, "mcp", "add", "context-drop", "--", exe, "mcp") },
	}}
	env, err := newEnv()
	if err != nil {
		return steps
	}
	path, brief := env.PiExtensionPath(), env.PiBriefingPath()
	return append(steps, harnessStep{
		Kind: "pi", Part: partTools, localDelivery: true, What: "extension in " + shortPath(path), Done: fileHas(path, string(agents.PiExtension)),
		apply: func() error { return writeFile(path, agents.PiExtension, 0o644) },
	}, harnessStep{
		Kind: "pi", Part: partBriefing, What: "briefing extension in " + shortPath(brief), Done: fileHas(brief, string(agents.PiBriefing)),
		apply: func() error { return writeFile(brief, agents.PiBriefing, 0o644) },
	})
}

func piRemovals(r *removals, home string) {
	env, err := newEnv()
	if err != nil {
		return
	}
	r.mcp("pi", mcpFile("pi", home), "mcpServers", "mcp", "remove", "context-drop")
	r.file("pi", "extension", env.PiExtensionPath())
	r.file("pi", "briefing extension", env.PiBriefingPath())
}
