package agentapi

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// Multiplexers Context Drop can start agents in, locate them in, and type into.
const (
	MuxTmux  = "tmux"
	MuxHerdr = "herdr"
	MuxRex   = "rex"
)

// Multiplexers lists the supported multiplexers, in the order a process is
// looked up in them (innermost first: a tmux running inside a rex block wins).
var Multiplexers = []string{MuxTmux, MuxHerdr, MuxRex}

// MuxDesktop is the `start --in` value that opens the agent's desktop app.
const MuxDesktop = "desktop"

// Apps that run agents for a person without a terminal of their own: they
// start Claude Code through its SDK and Codex as an app-server, and show the
// conversation in their own window. The agent underneath is the ordinary one,
// with its usual files, so it is found, read, and messaged like any other.
const (
	AppConductor = "conductor"
	AppT3Code    = "t3-code"
)

// LaunchApp names the app an `--in` value means: MuxDesktop for the agent's
// own desktop app, AppT3Code, or AppConductor. It is "" for a multiplexer.
func LaunchApp(in string) string {
	switch strings.ToLower(strings.TrimSpace(in)) {
	case MuxDesktop:
		return MuxDesktop
	case "t3", "t3code", AppT3Code, "t3 code":
		return AppT3Code
	case AppConductor:
		return AppConductor
	}
	return ""
}

// AppStarts reports whether `start --in` an app can start kind. The apps run
// many agents, but only these two are found and messaged once they are up.
func AppStarts(kind string) bool { return kind == Claude || kind == Codex }

// AppSendsPrompt reports whether starting kind in the app (a LaunchApp value)
// with prompt needs nobody at the app: T3 Code starts a thread from its
// command line, and the Codex desktop app runs a message queued for a thread
// when asked to wake it. The Claude desktop app and Conductor only fill the
// prompt in, and a person sends it.
func AppSendsPrompt(kind, app, prompt string) bool {
	switch app {
	case AppT3Code:
		return true
	case MuxDesktop:
		return kind == Codex && strings.TrimSpace(prompt) != ""
	}
	return false
}

// StartsUnattended reports whether an agent can be started `--in` in with nobody at the machine: in a
// multiplexer, or in an app that sends the prompt itself. The others only fill it in for a person to send.
func StartsUnattended(kind, in, prompt string) bool {
	app := LaunchApp(in)
	return app == "" || AppStarts(kind) && strings.TrimSpace(prompt) != "" && AppSendsPrompt(kind, app, prompt)
}

// Dari is the launcher that routes an agent through Dari (`dari <agent> ...`).
const Dari = "dari"

// Launchers are the launchers a start can name.
var Launchers = []string{Dari}

// ValidLauncher says why launcher, with args, cannot start an agent; nil when it can.
func ValidLauncher(launcher string, args []string) error {
	switch {
	case launcher == "" && len(args) > 0:
		return fmt.Errorf("launcher arguments need a launcher to go to (%s)", strings.Join(Launchers, ", "))
	case launcher != "" && !slices.Contains(Launchers, launcher):
		return fmt.Errorf("no launcher named %q: the launchers are %s", launcher, strings.Join(Launchers, ", "))
	}
	return nil
}

// Launch statuses (StartResult.Status).
const (
	// LaunchRegistered: the agent appears in `cdrop list` and accepts messages.
	LaunchRegistered = "registered"
	// LaunchWaitingForTrust: the agent is waiting for its folder to be trusted.
	LaunchWaitingForTrust = "waiting_for_trust"
	// LaunchWaitingForSetup: the agent is at a login or other first-run screen.
	LaunchWaitingForSetup = "waiting_for_setup"
	// LaunchNotRegistered: the agent did not appear before the timeout.
	LaunchNotRegistered = "not_registered"
	// LaunchStarted: Launch did not wait.
	LaunchStarted = "started"
)

// WorktreeSpec selects a new checkout, never its path. Branch alone resumes a
// branch; Branch and Base create one. Detach leaves HEAD at a commit instead.
type WorktreeSpec struct {
	Branch string `json:"branch,omitempty"`
	Base   string `json:"base,omitempty"`
	Detach string `json:"detach,omitempty"`
}

// WorktreeResult identifies the checkout a start actually created.
type WorktreeResult struct {
	Worktree    string `json:"worktree,omitempty"`
	Branch      string `json:"branch,omitempty"`
	DetachedSHA string `json:"detached_sha,omitempty"`
}

func (w WorktreeResult) Description() string {
	if w.Worktree == "" {
		return ""
	}
	if w.Branch != "" {
		return fmt.Sprintf(", worktree %s (branch %s)", w.Worktree, w.Branch)
	}
	return fmt.Sprintf(", worktree %s (detached at %s)", w.Worktree, w.DetachedSHA)
}

// maxTitle is the most characters a title keeps: a tab bar has room for few.
const maxTitle = 40

// Title is what the tab, window, or block a new agent opens in is called, so that a person coming back to
// a row of them can tell which is which: the name it was started with. `cdrop start` and the start tools
// require one for a multiplexer (see HasName); with none, as an app thread may have, it is the harness and
// the folder it starts in, like "claude-fix-login" (a worktree's folder,
// which is named for its work). It is never made from the prompt, which may hold anything, nor from more
// of the path than the folder's own name.
func Title(kind, dir, name string) string {
	if t := cleanTitle(name); t != "" {
		return t
	}
	folder := ""
	if d := filepath.Clean(dir); dir != "" && d != filepath.Dir(d) {
		folder = cleanTitle(filepath.Base(d))
	}
	if folder == "" {
		return cleanTitle(kind)
	}
	return cleanTitle(kind + "-" + folder)
}

// HasName reports whether name is one a title can be made of: a name of blanks, dashes, or invisible
// characters is none.
func HasName(name string) bool { return cleanTitle(name) != "" }

// cleanTitle makes a name safe to show as a title: on one line, without control or invisible formatting
// characters (such as those that reverse the text after them), without a leading "-" that a multiplexer's
// command would read as a flag, and cut to maxTitle characters.
func cleanTitle(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case unicode.Is(unicode.Cf, r), r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, s)
	s = strings.TrimLeft(strings.Join(strings.Fields(s), " "), "- ")
	if r := []rune(s); len(r) > maxTitle {
		s = strings.TrimRight(string(r[:maxTitle-1]), " ") + "…"
	}
	return s
}
