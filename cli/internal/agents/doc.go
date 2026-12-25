// Package agents discovers live coding-agent sessions (Claude Code, Codex, Pi,
// OpenCode, and Antigravity CLI) on this machine, gives each a deterministic ID, reads
// their transcripts, and delivers messages to them through each agent's own
// channel.
//
// The package is one directory, and a file's name says which part it is:
//
//   - session.go, provider.go, env.go: what every part shares. A Session is one live agent, a Provider
//     adapts one kind of agent, and an Env is the machine they are found on (its processes, files and
//     commands), which a test replaces with a made-up one.
//   - harness_<kind>*.go: one agent program each (claude, codex, pi, opencode, antigravity): its
//     Provider, which finds its sessions, reads their state and sends to them. A harness's part of
//     a feature every harness has sits in that feature's file: ask.go, lineage.go and lineage_forks.go.
//   - mux_*.go: the terminal multiplexers agents run in (tmux, herdr, rex), behind the one interface in
//     mux.go, and what is read from and typed into a pane (mux_pane.go).
//   - app_*.go: desktop apps that run agents with no terminal: the agents' own (app_desktop.go), T3 Code
//     (app_t3.go), and telling which app hosts a session (app_host.go).
//   - agents.go: discovery across every provider, sending, and waiting for a reply.
//   - launch.go, launcher.go, firstrun.go, worktree.go: starting an agent, in a pane or an app, through
//     another program, past its first-run screens, in a checkout of its own.
//   - approval.go, terminal.go: the permission prompts agents wait at, and the screens they are read off and
//     answered on.
//   - stop.go, orphans.go: ending an agent Context Drop started, and the ones whose starter is gone.
//   - ask.go, names.go, seen.go, lineage.go, self.go, holder.go, clients.go: asking a copy of an agent,
//     naming agents for their work, telling when a message was taken in, which session continues which,
//     and which session a process belongs to.
//   - transcript.go: the messages of a Claude Code, Codex, Pi or Antigravity session, read by Dari's
//     transcripts package, which knows their file formats.
//   - files.go, tools.go, title.go, lockfile.go: reading session files, summarizing tool calls, tab titles,
//     and JSON files changed under a lock.
//
// A test sits beside the file it tests, under the same name. testkit_test.go holds what the tests share:
// fakeHost, a machine made of maps, and the helpers that write its files. e2e_*_test.go run only when
// CONTEXT_DROP_E2E is set (`make e2e`), against real multiplexers.
package agents
