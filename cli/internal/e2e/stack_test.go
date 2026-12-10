package e2e

import "testing"

// TestStackEndToEnd builds and runs the real binaries (cdrop, context-drop-server,
// context-drop-mods, context-drop-linear, context-drop-slack) together on loopback ports with
// temp SQLite databases, real Deno, and fake Slack/Linear/GitHub/worker HTTP APIs.
func TestStackEndToEnd(t *testing.T) {
	s := startStack(t)

	t.Run("Mods", func(t *testing.T) {
		runScenarioMods(t, s)
	})
	t.Run("Extensions", func(t *testing.T) {
		runScenarioExtensions(t, s)
	})
	t.Run("Linear", func(t *testing.T) {
		runScenarioLinear(t, s)
	})
	t.Run("SlackCutover", func(t *testing.T) {
		runScenarioSlackCutover(t, s)
	})
}
