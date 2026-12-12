package agents

import (
	"context"
	"strings"
	"time"
)

// Codex 0.177 can leave the rollout unchanged for the entire time an
// escalation is on screen. Read the shared daemon once per discovery, outside
// the rollout cache. Never subscribe to requests or answer them.
func codexLiveStatus(ctx context.Context, env *Env, procs map[int]Process, sessions []Session) {
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var rpc *codexRPC
	tried := false
	for i := range sessions {
		s := &sessions[i]
		if s.App != "" || s.Subagent || (s.Status != StatusWorking && s.Status != StatusBlocked) {
			continue
		}
		managed := s.daemonPID != 0 || strings.Contains(procs[s.PID].Command, "--managed-daemon")
		if managed && !tried && env.CodexServer != nil {
			tried = true
			server, err := env.CodexServer(probe, env.codexBin(probe, *s), "", "")
			if err == nil {
				defer server.Close()
				client := &codexRPC{server: server}
				if client.initialize() == nil {
					rpc = client
				}
			}
		}
		if managed && rpc != nil && probe.Err() == nil {
			if status := rpc.threadStatus(s.NativeID); status != "" {
				s.Status = status
				continue
			}
		}
		// A private or older server may have no readable live status. Only
		// inspect a pane attributable to this thread, never the daemon's pane.
		if s.Status == StatusWorking && (!managed || s.daemonPID != 0) {
			if screen, err := Capture(ctx, env, *s, 80); err == nil && codexApprovalScreen(screen) {
				s.Status = StatusBlocked
			}
		}
	}
}

func (c *codexRPC) threadStatus(id string) string {
	result, err := c.call("thread/read", map[string]any{"threadId": id, "includeTurns": false})
	if err != nil {
		return ""
	}
	status := obj(result, "thread", "status")
	switch str(status, "type") {
	case "idle":
		return StatusIdle
	case "active":
		flags, ok := status["activeFlags"].([]any)
		if !ok {
			return ""
		}
		for _, flag := range flags {
			if flag == "waitingOnApproval" || flag == "waitingOnUserInput" {
				return StatusBlocked
			}
		}
		return StatusWorking
	}
	return ""
}

// Rex includes scrollback. Require the numbered menu, selection cursor and
// final rejection choice at the bottom. A long command can push the question
// out of the capture, in which case require the confirmation hint instead.
func codexApprovalScreen(screen string) bool {
	const question = "Would you like to run the following command?"
	var header, first, selected, rejected, hint bool
	for _, line := range strings.Split(strings.TrimSpace(screen), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line == question {
			header, first, selected, rejected, hint = true, false, false, false, false
			continue
		}
		if rejected {
			if !hint && strings.HasPrefix(strings.ToLower(line), "press enter to confirm") {
				hint = true
				continue
			}
			header, first, selected, rejected, hint = false, false, false, false, false
		}
		choice, cursor := strings.CutPrefix(line, "› ")
		number, label, _ := strings.Cut(choice, ". ")
		switch {
		case number == "1" && strings.HasPrefix(label, "Yes, proceed"):
			first, selected = true, cursor
		case first && (number == "2" || number == "3"):
			selected = selected || cursor
			rejected = strings.HasPrefix(label, "No, and tell Codex") ||
				strings.HasPrefix(label, "No, continue without running it")
		}
	}
	return selected && rejected && (header || hint)
}
