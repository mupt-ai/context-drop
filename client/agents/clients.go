package agents

import (
	"context"
	"strings"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// ServerHeld reports whether a harness keeps its sessions in a background server and not in the
// program a person types into: Codex's interface talks to its app-server, OpenCode's to its service.
// Such a session is no child of whatever started the interface, so it cannot be found by its process.
func ServerHeld(kind string) bool { return kind == agentapi.Codex || kind == agentapi.OpenCode }

// ClientsIn returns the interfaces of a server-held harness that run in dir: the programs people type
// into, not the server behind them. With exactly one in a directory, a session that appears there is
// that one's.
func ClientsIn(ctx context.Context, env *Env, kind, dir string) ([]Process, error) {
	procs, err := env.Procs(ctx)
	if err != nil {
		return nil, err
	}
	var clients []Process
	var pids []int
	for _, p := range procs {
		if isClient(kind, p) {
			clients = append(clients, p)
			pids = append(pids, p.PID)
		}
	}
	if len(clients) == 0 {
		return nil, nil
	}
	cwds, err := env.Cwds(ctx, pids)
	if err != nil {
		return nil, err
	}
	want := canonicalDir(dir)
	here := clients[:0]
	for _, c := range clients {
		if canonicalDir(cwds[c.PID]) == want {
			here = append(here, c)
		}
	}
	return here, nil
}

// isClient reports whether p is a harness's interface, as its provider tells one from its server.
func isClient(kind string, p Process) bool {
	switch kind {
	case agentapi.Codex:
		return commandBase(p.Command) == "codex" && p.TTY != "" && !strings.Contains(p.Command, " app-server")
	case agentapi.OpenCode:
		if !strings.HasPrefix(commandBase(p.Command), "opencode") {
			return false
		}
		sub := ""
		if fields := strings.Fields(p.Command); len(fields) > 1 {
			sub = fields[1]
		}
		switch sub {
		case "serve", "api", "service", "upgrade", "update", "auth", "models", "mcp", "plugin", "stats", "debug", "session", "acp":
			return false
		}
		return true
	}
	return false
}

// CanonicalDir is a directory as sessions and processes name it, so two spellings of one compare equal.
func CanonicalDir(dir string) string { return canonicalDir(dir) }
