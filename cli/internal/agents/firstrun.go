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
	// Setup takes precedence when a previous folder question is still visible.
	setupScreen = regexp.MustCompile(`(?i)select login method|choose the text style|sign in with chatgpt|` +
		`do you want to use this api key|provide your own api key|(?:sign|log) in with google|paste the authorization code|` +
		`in bypass permissions mode|do you want to (?:allow|proceed)|allow (?:claude|antigravity) to|apply full access for this session|` +
		`select (?:an )?authentication method|choose (?:a |your )?permission mode`)
	// A longer option can wrap just after a label that would be safe by itself.
	trustContinuation = regexp.MustCompile(`(?i)^(and |without |including |for all |with full |bypass |skip )`)
	// A selected menu option: "❯ Yes, I trust this folder", "› 1. Yes, continue", "⟩ 1  Trust and continue".
	selectedOption = regexp.MustCompile(`^\s*[❯›>⟩➜▶]\s*(?:\d+\.?\s+)?(.+)$`)
	yesOption      = regexp.MustCompile(`(?i)^(yes, i trust this folder|trust and continue)$`)
	noOption       = regexp.MustCompile(`(?i)^(no, (exit|quit)|exit|quit|open restricted)$`)
)

// firstRunScreen reports which first-run screen, if any, the bottom of a pane shows.
func firstRunScreen(screen string) string {
	tail := lastLines(screen, firstRunLines)
	switch {
	case setupScreen.MatchString(tail):
		return ScreenSetup
	case trustScreen.MatchString(tail):
		return ScreenTrust
	}
	return ""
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
