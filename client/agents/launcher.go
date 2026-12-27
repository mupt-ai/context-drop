package agents

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A launcher is a program that starts an agent for it, named before the agent: `dari pi --local` runs Pi
// through Dari, on this machine's local model. The ones Context Drop knows are typed here, so a caller on
// another machine names one by its word and never writes a command line: the machine finds the program
// itself (Env.Bin), and every word after the agent's kind goes to it as one argument, as written.

// Dari is the launcher that routes an agent through Dari (`dari <agent> ...`).
const Dari = "dari"

// Launchers are the launchers a start can name.
var Launchers = []string{Dari}

// Dari's own flags, straight after the agent's kind: --local runs it on this machine's local model (Dari
// still offers its router's hosted models beside it), --private on the local model alone, until a person
// at the agent's terminal lets it leave. Either may be followed by the local model's name.
const (
	DariLocal   = "--local"
	DariPrivate = "--private"
)

// localModelName is the shape of a local model's name as Dari gives them (`dari local list`).
var localModelName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// LocalInference says whether a launcher and its arguments start the agent on this machine's local model,
// and how: DariLocal or DariPrivate, "" when they do not. model is the local model named, "" for the
// launcher's default. rest are the launcher arguments after those, which the launcher passes to the
// agent.
func LocalInference(launcher string, args []string) (flag, model string, rest []string) {
	if launcher != Dari || len(args) == 0 || (args[0] != DariLocal && args[0] != DariPrivate) {
		return "", "", args
	}
	flag, rest = args[0], args[1:]
	if len(rest) > 0 && localModelName.MatchString(rest[0]) {
		model, rest = rest[0], rest[1:]
	}
	return flag, model, rest
}

// AgentArgs are the words the agent itself is started with: the launcher's arguments past its own flags,
// which it passes on, and then args. What they ask of the agent (Codex's resume, Antigravity's one-shot
// flags) is read from these, wherever they were given.
func AgentArgs(launcher string, launcherArgs, args []string) []string {
	if launcher == "" {
		return args
	}
	_, _, rest := LocalInference(launcher, launcherArgs)
	return append(slices.Clone(rest), args...)
}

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

// LauncherPath is where this machine runs launcher from, or an error saying it has none: checked before
// anything starts, so a missing launcher never leaves the agent to start another way.
func LauncherPath(env *Env, launcher string) (string, error) {
	bin := env.Bin(launcher)
	path, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("%s is not installed here (no %s on the PATH)", launcher, bin)
	}
	return path, nil
}

// OnLocalInference reports whether the agent with process pid was started on its machine's local model,
// by a launcher among its parent processes (`dari pi --local`, `dari pi --private`): a question about it
// is not sent to a model elsewhere.
func OnLocalInference(ctx context.Context, env *Env, pid int) bool {
	if pid <= 0 || env.Processes == nil {
		return false
	}
	procs, err := env.Procs(ctx)
	if err != nil {
		return false
	}
	seen := map[int]bool{}
	for p, ok := procs[pid]; ok && !seen[p.PID] && p.PID > 1; p, ok = procs[p.PPID] {
		seen[p.PID] = true
		if localLaunch(p.Command) {
			return true
		}
	}
	return false
}

// localLaunch reports whether a command line is a launcher starting an agent on local inference.
func localLaunch(command string) bool {
	words := strings.Fields(command)
	// A launcher that is a script runs under its interpreter: `node /path/dari pi --local`.
	for len(words) > 0 && filepath.Base(words[0]) != Dari && isInterpreter(words[0]) {
		words = words[1:]
	}
	if len(words) < 3 || filepath.Base(words[0]) != Dari || !slices.Contains(Kinds, words[1]) {
		return false
	}
	flag, _, _ := LocalInference(Dari, words[2:])
	return flag != ""
}

func isInterpreter(word string) bool {
	base := filepath.Base(word)
	return strings.HasPrefix(base, "node") || strings.HasPrefix(base, "bun") || strings.HasPrefix(base, "python")
}
