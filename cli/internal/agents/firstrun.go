package agents

import (
	"regexp"
	"strings"
)

// First-run screens a new agent can stop at before it accepts messages.
const (
	// ScreenTrust is a prompt to trust the working directory.
	ScreenTrust = "trust"
	// ScreenSetup is a login, onboarding, or other first-run screen.
	ScreenSetup = "setup"
)

// firstRunLines is how much of the bottom of a pane is checked for a first-run screen.
const firstRunLines = 40

var (
	trustScreen = regexp.MustCompile(`(?i)do you trust the (files|contents)|trust this folder\?|yes, i trust this folder|` +
		`project you created or one you trust|allow codex to work in this folder|do you trust this workspace`)
	// Only what the screens themselves say. A pane also shows the prompt and the agent's work, so words a
	// task may well use ("do you want to proceed?", which agents also ask before a command) stay out.
	setupScreen = regexp.MustCompile(`(?i)select login method|choose the text style|sign in with chatgpt|` +
		`do you want to use this api key|provide your own api key|opening your browser to sign in with google|` +
		`in a browser to (?:sign|log) in with google|running in bypass permissions mode|apply full access for this session`)
	// A longer option can wrap just after a label that would be safe by itself.
	trustContinuation = regexp.MustCompile(`(?i)^(and |without |including |for all |with full |bypass |skip )`)
	// A selected menu option: "❯ Yes, I trust this folder", "› 1. Yes, continue", "⟩ 1  Trust and continue".
	selectedOption = regexp.MustCompile(`^\s*[❯›>⟩➜▶]\s*(?:\d+\.?\s+)?(.+)$`)
	yesOption      = regexp.MustCompile(`(?i)^(yes, i trust this folder|trust and continue)$`)
	noOption       = regexp.MustCompile(`(?i)^(no, (exit|quit)|exit|quit|open restricted)$`)
)

// firstRunScreen reports which first-run screen, if any, the bottom of a pane shows. The last one on the
// pane is the one that is up: what is above it was answered already, or is the command that started the
// agent, prompt included.
func firstRunScreen(screen string) string {
	tail := lastLines(screen, firstRunLines)
	trust, setup := lastMatch(trustScreen, tail), lastMatch(setupScreen, tail)
	switch {
	case setup > trust:
		return ScreenSetup
	case trust >= 0:
		return ScreenTrust
	}
	return ""
}

// lastMatch is where the last match of re in s starts, or -1.
func lastMatch(re *regexp.Regexp, s string) int {
	if all := re.FindAllStringIndex(s, -1); len(all) > 0 {
		return all[len(all)-1][0]
	}
	return -1
}

// trustKey returns the key that moves a folder-trust prompt towards trusting
// the folder: "enter" when the selected option trusts it, "down" when it
// declines, and "" when the menu cannot be read safely. Options that also
// waive approvals ("without asking for approval") are never chosen.
func trustKey(screen string) string {
	if firstRunScreen(screen) != ScreenTrust {
		return ""
	}
	lines := strings.Split(lastLines(screen, firstRunLines), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		m := selectedOption.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		option := strings.TrimSpace(m[1])
		if i+1 < len(lines) && trustContinuation.MatchString(strings.TrimSpace(lines[i+1])) {
			return ""
		}
		switch {
		// Older Codex uses a generic label. Require its directory question
		// and the paired decline option, not just a stale trust heading.
		case strings.EqualFold(option, "Yes, continue") && strings.Contains(screen, "Do you trust the contents of this directory?") &&
			i+1 < len(lines) && strings.TrimSpace(lines[i+1]) == "2. No, quit":
			return "enter"
		case yesOption.MatchString(option):
			return "enter"
		case noOption.MatchString(option):
			return "down"
		}
		return ""
	}
	return ""
}
