package slack

import (
	"bytes"
	"image"
	_ "image/png"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/agents"
)

// Every harness has a picture its agents post under, and it is one Slack takes: a PNG, square.
func TestEveryHarnessHasASlackIcon(t *testing.T) {
	for _, kind := range agents.Kinds {
		raw, err := icons.ReadFile("icons/" + kind + ".png")
		if err != nil {
			t.Errorf("%s: %v", kind, err)
			continue
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil || format != "png" || cfg.Width != cfg.Height || cfg.Width < 128 {
			t.Errorf("%s: %s %dx%d, %v", kind, format, cfg.Width, cfg.Height, err)
		}
	}
}

func TestAnAgentPostsUnderItsNameAndMachine(t *testing.T) {
	long := strings.Repeat("x", 100)
	for _, c := range []struct{ name, agent, want string }{
		{"fix   login", "laptop/cc-00000001", "fix login (laptop)"},
		{"", "laptop/cx-00000001", "codex cx-00000001 (laptop)"},
		{"  ", "laptop/zz-00000001", "zz-00000001 (laptop)"},
		{"fix login (laptop)", "laptop/cc-00000001", "fix login (laptop)"},
		// A persistent agent's address names it already.
		{"ops", "agent-ops/pi-00000001", "ops"},
		// Slack shows at most 80 characters of a name, and the machine is kept.
		{long, "laptop/cc-00000001", strings.Repeat("x", 80-len(" (laptop)")) + " (laptop)"},
		{"alex", "not an agent", "alex"},
	} {
		if got := agentUsername(c.name, c.agent); got != c.want {
			t.Errorf("agentUsername(%q, %q) = %q, want %q", c.name, c.agent, got, c.want)
		}
	}
}
