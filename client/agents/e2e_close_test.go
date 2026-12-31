package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// muxTab is a tab (tmux, rex: window) and one pane in it, as the multiplexer under test names them.
type muxTab struct {
	session, tab, pane string
}

// TestHelperTabsCloseEndToEnd drives the real tmux, herdr, and rex, each on a server of its own (see
// e2e_test.go), through the end of an agent that another agent started: its tab closes when it exits, when
// it is stopped, and when the agent it was started for has ended, and no tab or pane a person opened goes
// with it.
func TestHelperTabsCloseEndToEnd(t *testing.T) {
	if os.Getenv("CONTEXT_DROP_E2E") == "" {
		t.Skip("set CONTEXT_DROP_E2E=1 (or run `make e2e`) to drive the real tmux, herdr, and rex, each on a server of its own")
	}
	for name, start := range map[string]func(t *testing.T, dir, home string) realMux{agentapi.MuxTmux: startTmux, agentapi.MuxHerdr: startHerdr, agentapi.MuxRex: startRex} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "cdrop-e2e-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			if dir, err = filepath.EvalSymlinks(dir); err != nil {
				t.Fatal(err)
			}
			home, work, ctl := filepath.Join(dir, "home"), filepath.Join(dir, "home", "code", "billing"), filepath.Join(dir, "ctl")
			for _, d := range []string{work, ctl, filepath.Join(home, ".claude", "sessions")} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			m := start(t, dir, home)

			// The agent registers as a Claude Code session does, says where it runs, and works until it is
			// told to exit (a file named for its process), ended by a signal, or its pane is closed.
			bin := filepath.Join(dir, "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			sessions := filepath.Join(home, ".claude", "sessions")
			agent := filepath.Join(bin, "claude")
			script := "#!/bin/sh\n" +
				"printf '{\"pid\":%d,\"sessionId\":\"helper-%d\",\"cwd\":\"%s\",\"status\":\"idle\"}' $$ $$ \"$(pwd -P)\" > " + ShellJoin([]string{sessions}) + "/$$.json\n" +
				"echo \"ready pid=$$ cwd=$(pwd -P)\"\n" +
				"while [ ! -e " + ShellJoin([]string{ctl}) + "/exit-$$ ]; do sleep 0.1; done\n" +
				"rm -f " + ShellJoin([]string{sessions}) + "/$$.json\n"
			if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			vars := map[string]string{"CONTEXT_DROP_CLAUDE_BIN": agent}
			for _, other := range agentapi.Multiplexers {
				vars["CONTEXT_DROP_"+strings.ToUpper(other)+"_BIN"] = filepath.Join(dir, "not-installed")
			}
			vars["CONTEXT_DROP_"+strings.ToUpper(m.name)+"_BIN"] = m.bin
			newEnv := func() (*Env, error) {
				env, err := NewEnv()
				if err != nil {
					return nil, err
				}
				env.Home, env.Getenv = home, func(key string) string { return vars[key] }
				return env, nil
			}
			ctx := context.Background()
			run := func(args ...string) []byte {
				t.Helper()
				out, err := exec.Command(m.bin, args...).Output()
				if err != nil {
					var stderr []byte
					if exit, ok := err.(*exec.ExitError); ok {
						stderr = exit.Stderr
					}
					t.Fatalf("%s %s: %v: %s", m.name, strings.Join(args, " "), err, stderr)
				}
				return out
			}
			decode := func(out []byte, v any) {
				t.Helper()
				if err := json.Unmarshal(out, v); err != nil {
					t.Fatalf("read %s's answer %q: %v", m.name, out, err)
				}
			}

			// panes and tabs are every pane and tab the server has, by ID.
			panes := func() map[string]bool {
				t.Helper()
				found := map[string]bool{}
				switch m.name {
				case agentapi.MuxTmux:
					for _, id := range strings.Fields(string(run("list-panes", "-a", "-F", "#{pane_id}"))) {
						found[id] = true
					}
				case agentapi.MuxHerdr:
					var list struct{ Result struct{ Panes []herdrPane } }
					decode(run("pane", "list"), &list)
					for _, p := range list.Result.Panes {
						found[p.PaneID] = true
					}
				case agentapi.MuxRex:
					var list rexSessions
					decode(run("ls", "--json"), &list)
					for _, s := range list.Sessions {
						var blocks struct{ Blocks []rexBlock }
						decode(run("block", "ls", "-s", s.SessionID, "--json"), &blocks)
						for _, b := range blocks.Blocks {
							found[b.BlockID] = true
						}
					}
				}
				return found
			}
			tabs := func() map[string]bool {
				t.Helper()
				found := map[string]bool{}
				switch m.name {
				case agentapi.MuxTmux:
					for _, id := range strings.Fields(string(run("list-windows", "-a", "-F", "#{window_id}"))) {
						found[id] = true
					}
				case agentapi.MuxHerdr:
					var list struct{ Result struct{ Tabs []herdrNamed } }
					decode(run("tab", "list"), &list)
					for _, tab := range list.Result.Tabs {
						found[tab.TabID] = true
					}
				case agentapi.MuxRex:
					var list rexSessions
					decode(run("ls", "--json"), &list)
					for _, s := range list.Sessions {
						var windows struct {
							Windows []struct {
								WindowID string `json:"window_id"`
							}
						}
						decode(run("window", "ls", "-s", s.SessionID, "--json"), &windows)
						for _, w := range windows.Windows {
							found[w.WindowID] = true
						}
					}
				}
				return found
			}
			// tabOf is the tab a live pane is in.
			tabOf := func(loc Location) muxTab {
				t.Helper()
				at := muxTab{session: firstNonEmpty(loc.scope, loc.Session), tab: loc.Window, pane: loc.Pane}
				if m.name == agentapi.MuxTmux {
					at.tab = strings.TrimSpace(string(run("display-message", "-p", "-t", loc.Pane, "#{window_id}")))
				}
				return at
			}

			// A person's own tab, with a shell in it, in a session of its own.
			var person muxTab
			switch m.name {
			case agentapi.MuxTmux:
				f := strings.Fields(string(run("new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id} #{window_id}")))
				person = muxTab{session: "work", tab: f[1], pane: f[0]}
				// This person keeps the panes of ended commands for their own work; a helper's still closes.
				run("set-option", "-g", "remain-on-exit", "on")
			case agentapi.MuxHerdr:
				var created struct {
					Result struct {
						RootPane herdrPane `json:"root_pane"`
					}
				}
				decode(run("workspace", "create", "--label", "work", "--cwd", work, "--no-focus"), &created)
				p := created.Result.RootPane
				person = muxTab{session: p.WorkspaceID, tab: p.TabID, pane: p.PaneID}
			case agentapi.MuxRex:
				var created struct {
					SessionID string `json:"session_id"`
					Windows   []struct {
						WindowID string   `json:"window_id"`
						BlockIDs []string `json:"block_ids"`
					} `json:"initial_windows"`
				}
				decode(run("new", "work", "--cwd", work, "--json"), &created)
				person = muxTab{session: created.SessionID, tab: created.Windows[0].WindowID, pane: created.Windows[0].BlockIDs[0]}
			}
			// typeInto types a command line into a pane's shell and presses Enter, as a person would.
			typeInto := func(at muxTab, line string) {
				t.Helper()
				switch m.name {
				case agentapi.MuxTmux:
					run("send-keys", "-t", at.pane, "-l", line)
					run("send-keys", "-t", at.pane, "Enter")
				case agentapi.MuxHerdr:
					run("pane", "run", at.pane, line)
				case agentapi.MuxRex:
					run("send", "-s", at.session, "-b", at.pane, line+"\n")
				}
			}
			personIntact := func(when string) {
				t.Helper()
				if !tabs()[person.tab] || !panes()[person.pane] {
					t.Errorf("%s, the person's own tab %s (pane %s) is gone", when, person.tab, person.pane)
				}
			}
			ended := func(pid int) bool {
				env, _ := newEnv()
				procs, err := env.FreshProcs(ctx)
				_, alive := procs[pid]
				return err == nil && !alive
			}
			gone := func(what string, at muxTab, pid int) {
				t.Helper()
				eventually(t, what+": its pane, its tab, and its process to be gone", func() bool {
					return !panes()[at.pane] && !tabs()[at.tab] && ended(pid)
				})
			}

			// The agent that starts the helpers: a process of this machine's.
			boss := exec.Command("sleep", "600")
			if err := boss.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = boss.Process.Kill(); _, _ = boss.Process.Wait() })
			starter := Starter{ID: "cc-boss", PID: boss.Process.Pid}

			// helper starts an agent for the boss, as the start tool does, and waits for it to register.
			helper := func(name string, at Placement) (Session, muxTab) {
				t.Helper()
				res, err := Launch(ctx, newEnv, []Provider{claudeProvider{}}, LaunchOptions{Kind: agentapi.Claude, Dir: work, Name: name, Mux: m.name, At: at,
					StartedBy: starter, Timeout: 30 * time.Second, Interval: 100 * time.Millisecond})
				if err != nil || !res.Registered {
					t.Fatalf("start %s: %+v, %v", name, res, err)
				}
				env, _ := newEnv()
				if by, err := env.StartedFor(ctx, res.Session); err != nil || by != starter.ID {
					t.Fatalf("%s was started for %q (%v), want %s", name, by, err, starter.ID)
				}
				return res.Session, tabOf(res.Location)
			}
			stop := func(s Session) string {
				t.Helper()
				env, _ := newEnv()
				action, err := Stop(ctx, env, s, StopOptions{})
				if err != nil {
					t.Fatalf("stop %s: %v", s.ID, err)
				}
				return action.How
			}

			// A helper that finishes and exits takes its tab with it. herdr ran agents in its pane's shell,
			// which stayed open, idle, after the agent ended.
			exits, exitsAt := helper("Exits When Done", Placement{})
			if exitsAt.tab == person.tab {
				t.Fatalf("the helper opened in the person's tab %s", person.tab)
			}
			if err := os.WriteFile(filepath.Join(ctl, "exit-"+strconv.Itoa(exits.PID)), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			gone("a helper that exited", exitsAt, exits.PID)
			personIntact("after a helper exited")

			// One that is stopped has its tab closed, and ends.
			stopped, stoppedAt := helper("Stopped When Done", Placement{})
			if how := stop(stopped); how != "closed "+m.name+" pane "+stoppedAt.pane {
				t.Errorf("the helper was stopped by %q, want its pane closed", how)
			}
			gone("a stopped helper", stoppedAt, stopped.PID)
			personIntact("after a helper was stopped")

			// One split beside the person's pane closes alone: the tab is theirs.
			split, splitAt := helper("Split Beside", Placement{Session: person.session, Pane: person.pane})
			if splitAt.tab != person.tab {
				t.Fatalf("the split opened in tab %s, want the person's %s", splitAt.tab, person.tab)
			}
			stop(split)
			eventually(t, "the split helper's pane and process to be gone", func() bool { return !panes()[splitAt.pane] && ended(split.PID) })
			personIntact("after a helper split beside them was stopped")

			// One whose tab the person split for their own work closes alone too, and the tab stays theirs.
			shared, sharedAt := helper("Tab Shared Later", Placement{})
			var theirs string
			switch m.name {
			case agentapi.MuxTmux:
				theirs = strings.TrimSpace(string(run("split-window", "-d", "-t", sharedAt.pane, "-P", "-F", "#{pane_id}")))
			case agentapi.MuxHerdr:
				var created struct{ Result struct{ Pane herdrPane } }
				decode(run("pane", "split", sharedAt.pane, "--direction", "down", "--no-focus"), &created)
				theirs = created.Result.Pane.PaneID
			case agentapi.MuxRex:
				var created struct {
					BlockIDs []string `json:"block_ids"`
				}
				decode(run("run", "-s", sharedAt.session, "-b", sharedAt.pane, "--split", "below", "--focus=false", "--json", "--", "sleep", "600"), &created)
				theirs = created.BlockIDs[0]
			}
			stop(shared)
			eventually(t, "the helper in a shared tab to end", func() bool { return !panes()[sharedAt.pane] && ended(shared.PID) })
			if !tabs()[sharedAt.tab] || !panes()[theirs] {
				t.Errorf("stopping a helper closed the tab %s it shared with the person's pane %s", sharedAt.tab, theirs)
			}

			// An agent the person started in their own tab is ended by a signal, and their tab keeps its shell.
			typeInto(person, ShellJoin([]string{agent}))
			var theirAgent Session
			eventually(t, "the person's agent to register", func() bool {
				env, _ := newEnv()
				for _, s := range Discover(ctx, env, []Provider{claudeProvider{}}).Sessions {
					if s.PID > 0 && s.PID != exits.PID && s.PID != stopped.PID && s.PID != split.PID && s.PID != shared.PID {
						theirAgent = s
						return true
					}
				}
				return false
			})
			if how := stop(theirAgent); !strings.HasPrefix(how, "sent SIGTERM") {
				t.Errorf("the person's agent was stopped by %q, want a signal", how)
			}
			eventually(t, "the person's agent to end", func() bool { return ended(theirAgent.PID) })
			time.Sleep(500 * time.Millisecond) // a tab that was going to close has by now
			personIntact("after the agent the person started was stopped")

			// A helper outlives the agent it was started for: it is left while the boss runs, and ended,
			// with its tab, once the boss has gone.
			orphan, orphanAt := helper("Outlives Its Boss", Placement{})
			endOrphans := func() []Orphan {
				t.Helper()
				env, _ := newEnv()
				stopped, err := (&Reaper{}).End(ctx, env, Discover(ctx, env, []Provider{claudeProvider{}}))
				if err != nil {
					t.Fatalf("end orphans: %v", err)
				}
				return stopped
			}
			if got := endOrphans(); len(got) != 0 {
				t.Fatalf("helpers of a boss that still runs were stopped: %+v", got)
			}
			if !panes()[orphanAt.pane] {
				t.Fatalf("the helper's pane went while its boss runs")
			}
			_ = boss.Process.Kill()
			_, _ = boss.Process.Wait()
			got := endOrphans()
			if len(got) != 1 || got[0].Session.ID != orphan.ID || got[0].StartedBy != starter.ID {
				t.Fatalf("stopped %+v, want only %s", got, orphan.ID)
			}
			gone("a helper whose boss ended", orphanAt, orphan.PID)
			personIntact("after an orphaned helper was stopped")
			if !panes()[theirs] {
				t.Errorf("the person's pane %s went with the helpers", theirs)
			}
			fmt.Fprintf(os.Stderr, "%s: every helper's tab closed, and the person's tabs stayed\n", m.name)
		})
	}
}
