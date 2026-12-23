package e2e

import "testing"

// TestStackEndToEnd builds and runs the real binaries (cdrop, context-drop-server,
// context-drop-managed, context-drop-mods) on loopback ports with temp SQLite
// databases, real Deno, and fake Slack/Linear/GitHub/worker HTTP APIs.
//
// Mods and remote-extension scenarios run against the pure context-drop-server
// binary (no first-party extensions compiled in). Slack and Linear scenarios run
// in-process against the context-drop-managed binary.
func TestStackEndToEnd(t *testing.T) {
	pure := startStack(t, false)
	t.Run("Mods", func(t *testing.T) {
		runScenarioMods(t, pure)
	})
	t.Run("Extensions", func(t *testing.T) {
		runScenarioExtensions(t, pure)
	})

	managed := startStack(t, true)
	t.Run("Linear", func(t *testing.T) {
		runScenarioLinear(t, managed)
	})
	t.Run("MCP", func(t *testing.T) {
		runScenarioMCP(t, managed)
	})
	t.Run("Slack", func(t *testing.T) {
		runScenarioSlack(t, managed)
	})
}
