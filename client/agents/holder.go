package agents

import (
	"context"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// Holder is the process to follow for a session a person shared: the agent's own process, when it
// holds one conversation at a time. Whatever session that process holds next is the same agent
// starting over (Claude Code's /clear gives it a new session ID), so it is still theirs to share.
//
// There is none for a subagent, for a session an app runs in place of a terminal, or for a process
// that serves several sessions (a Codex app-server, OpenCode's service): the next session such a
// process holds may be someone else's conversation.
func Holder(ctx context.Context, env *Env, idx Index, s Session) (Process, bool) {
	if s.Subagent || s.PID <= 0 || s.App != "" || s.Agent == agentapi.OpenCode {
		return Process{}, false
	}
	proc, ok := env.Alive(ctx, s.PID)
	if !ok || (s.daemonPID == 0 && SharedServer(proc.Command)) {
		return Process{}, false
	}
	for _, other := range idx.Sessions {
		if other.PID == s.PID && !other.Subagent && other.ID != s.ID {
			return Process{}, false
		}
	}
	return proc, true
}

// UpdateJSON is updateJSON for the other packages that keep a small JSON file under the Context Drop
// home: it reads path into v under an exclusive lock, lets fn change it, and writes it back atomically
// when fn reports a change.
func UpdateJSON(path string, v any, fn func() (changed bool, err error)) error {
	return updateJSON(path, v, fn)
}
