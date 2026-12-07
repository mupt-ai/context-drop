package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"
)

// rexMux drives Rex through the rex CLI. Discovery passes --autostart=false so
// that listing agents never starts a Rex server.
type rexMux struct{}

// rexBin finds the rex executable, which ships inside Rex.app and is often not on PATH.
func (e *Env) rexBin() string {
	if v := e.Getenv("CONTEXT_DROP_REX_BIN"); v != "" {
		return v
	}
	if dir := e.Getenv("REX_BIN_DIR"); dir != "" {
		return filepath.Join(dir, "rex")
	}
	if path, err := exec.LookPath("rex"); err == nil {
		return path
	}
	for _, app := range []string{"/Applications/Rex.app", "/Applications/Rex Beta.app"} {
		bin := filepath.Join(app, "Contents", "Helpers", "Rex Server.rex", "Contents", "MacOS", "rex")
		if _, err := exec.LookPath(bin); err == nil {
			return bin
		}
	}
	return "rex"
}

// rexScope adds -s SESSION when the block's session is known.
func rexScope(args []string, session string) []string {
	if session != "" {
		return append(args, "-s", session)
	}
	return args
}

func (rexMux) open(ctx context.Context, env *Env, at Placement, dir, label string, argv []string) (Location, error) {
	args := rexScope([]string{"run"}, at.Session)
	if at.Window != "" {
		args = append(args, "-w", at.Window)
	}
	if at.Pane != "" {
		args = append(args, "-b", at.Pane)
	}
	if at.Window != "" || at.Pane != "" {
		args = append(args, "--split", "right") // rex places a block in a window only as a split
	}
	args = append(append(args, "--cwd", dir, "--label", label, "--json", "--"), argv...)
	out, err := env.Run(ctx, nil, env.rexBin(), args...)
	if err != nil {
		return Location{}, err
	}
	var created struct {
		WindowID string   `json:"window_id"`
		BlockIDs []string `json:"block_ids"`
	}
	if json.Unmarshal(out, &created) != nil || len(created.BlockIDs) == 0 {
		return Location{}, fmt.Errorf("rex did not report the new block: %s", oneLine(string(out), 200))
	}
	loc := Location{Mux: MuxRex, Session: at.Session, Window: created.WindowID, Pane: created.BlockIDs[0], Label: label, scope: at.Session}
	if loc.scope == "" {
		// Rex only finds a block outside the caller's session with -s, so
		// look up where a split placed by window or block alone landed.
		if found, ok := rexFind(ctx, env, loc.Pane); ok {
			loc.Session, loc.Window, loc.scope = found.Session, found.Window, found.scope
		}
	}
	return loc, nil
}

// rexFind finds which session holds a block.
func rexFind(ctx context.Context, env *Env, block string) (Location, bool) {
	rex := env.rexBin()
	out, err := env.Run(ctx, nil, rex, "--autostart=false", "--timeout=3s", "ls", "--json")
	if err != nil {
		return Location{}, false
	}
	var sessions rexSessions
	if json.Unmarshal(out, &sessions) != nil {
		return Location{}, false
	}
	for _, s := range sessions.Sessions {
		blocks, _ := rexBlocks(ctx, env, s.SessionID)
		for _, b := range blocks {
			if b.BlockID == block {
				return Location{Mux: MuxRex, Session: firstNonEmpty(s.Label, s.SessionID), Window: b.WindowID, Pane: b.BlockID, scope: s.SessionID}, true
			}
		}
	}
	return Location{}, false
}

type rexSessions struct {
	Sessions []struct {
		SessionID string `json:"session_id"`
		Label     string `json:"label"`
	} `json:"sessions"`
}

type rexBlock struct {
	BlockID  string `json:"block_id"`
	Label    string `json:"label"`
	WindowID string `json:"window_id"`
}

// rexBlocks lists a session's blocks, and whether rex answered.
func rexBlocks(ctx context.Context, env *Env, session string) ([]rexBlock, bool) {
	out, err := env.Run(ctx, nil, env.rexBin(), "--autostart=false", "--timeout=3s", "block", "ls", "-s", session, "--json")
	if err != nil {
		return nil, false
	}
	var list struct {
		Blocks []rexBlock `json:"blocks"`
	}
	if json.Unmarshal(out, &list) != nil {
		return nil, false
	}
	return list.Blocks, true
}

// rexRunsIn asks rex what the pane at runs now, and fails unless pid is still the process the scan
// found (the same start time) and is that pane's process or runs under it, read from the process
// table as it is now: the scan's may be from before the agent ended. A process stays in its pane, and
// rex never gives a closed block's ID to another, so this fails only when the agent has ended or what
// placed it there was wrong.
func rexRunsIn(ctx context.Context, env *Env, at Location, pid int) error {
	raw, err := env.Run(ctx, nil, env.rexBin(), append(rexScope([]string{"--autostart=false", "--timeout=3s", "block", "call", "process"}, at.scope), "-b", at.Pane)...)
	if err != nil {
		return fmt.Errorf("checking %s before typing into it: %w", at.describe(), err)
	}
	var info struct {
		Child      struct{ PID int } `json:"child"`
		Foreground struct{ PID int } `json:"foreground"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return fmt.Errorf("checking %s before typing into it: %w", at.describe(), err)
	}
	procs, err := env.FreshProcs(ctx)
	if err != nil {
		return fmt.Errorf("checking %s before typing into it: %w", at.describe(), err)
	}
	found, _ := env.Procs(ctx)
	if now, ok := procs[pid]; !ok || (!found[pid].Start.IsZero() && !now.Start.Equal(found[pid].Start)) {
		return fmt.Errorf("process %d has ended; typed nothing into %s", pid, at.describe())
	}
	for seen := 0; pid > 1 && seen < 64; seen++ {
		if pid == info.Child.PID || pid == info.Foreground.PID {
			return nil
		}
		p, ok := procs[pid]
		if !ok {
			break
		}
		pid = p.PPID
	}
	return fmt.Errorf("the agent no longer runs in %s; typed nothing", at.describe())
}

func (rexMux) locate(ctx context.Context, env *Env, pid int, _ string) (Location, bool) {
	if env.Panes != nil {
		return env.Panes.locate(ctx, env, pid)
	}
	return ancestorPane(ctx, env, pid, env.rexPanes(ctx))
}

// rexPanes maps the processes of every rex block in every session (its shell
// and foreground process) to the block.
func (e *Env) rexPanes(ctx context.Context) map[int]Location {
	e.rexOnce.Do(func() {
		e.rex = map[int]Location{}
		rex := e.rexBin()
		out, err := e.Run(ctx, nil, rex, "--autostart=false", "--timeout=3s", "ls", "--json")
		if err != nil {
			return
		}
		var sessions rexSessions
		if json.Unmarshal(out, &sessions) != nil {
			return
		}
		e.rexRead, e.rexWhole, e.rexMissed = true, true, map[string]bool{}
		for _, s := range sessions.Sessions {
			blocks, ok := rexBlocks(ctx, e, s.SessionID)
			if !ok {
				e.rexWhole, e.rexMissed[s.SessionID] = false, true
			}
			for _, b := range blocks {
				raw, err := e.Run(ctx, nil, rex, "--autostart=false", "--timeout=3s", "block", "call", "process", "-s", s.SessionID, "-b", b.BlockID)
				if err != nil {
					e.rexWhole, e.rexMissed[b.BlockID] = false, true
					continue
				}
				var info struct {
					Child      struct{ PID int } `json:"child"`
					Foreground struct{ PID int } `json:"foreground"`
				}
				if json.Unmarshal(raw, &info) != nil {
					e.rexWhole, e.rexMissed[b.BlockID] = false, true
					continue
				}
				loc := Location{Mux: MuxRex, Session: firstNonEmpty(s.Label, s.SessionID), Window: b.WindowID, Pane: b.BlockID, Label: b.Label,
					scope: s.SessionID, aliases: [3][]string{{s.SessionID}, nil, nil}}
				for _, pid := range []int{info.Child.PID, info.Foreground.PID} {
					if pid > 0 {
						e.rex[pid] = loc
					}
				}
			}
		}
	})
	return e.rex
}

func (rexMux) capture(ctx context.Context, env *Env, at Location, lines int) (string, error) {
	// rex prints the whole scrollback; keep the end.
	out, err := env.Run(ctx, nil, env.rexBin(), append(rexScope([]string{"capture"}, at.scope), "-b", at.Pane, "--trim")...)
	return lastLines(string(out), lines), err
}

func (m rexMux) submit(ctx context.Context, env *Env, at Location, text string) error {
	if _, err := env.Run(ctx, nil, env.rexBin(), append(rexScope([]string{"send"}, at.scope), "-b", at.Pane, singleLine(text))...); err != nil {
		return err
	}
	// Text and Enter arriving together read as a paste to some agents (Muse Code), which keep the
	// Enter as part of it and never submit. tmux's submit pauses the same way.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(submitPause):
	}
	return m.press(ctx, env, at, "enter")
}

func (rexMux) press(ctx context.Context, env *Env, at Location, key string) error {
	_, err := env.Run(ctx, nil, env.rexBin(), append(rexScope([]string{"send-key"}, at.scope), "-b", at.Pane, key)...)
	return err
}

func (rexMux) close(ctx context.Context, env *Env, at Location) error {
	_, err := env.Run(ctx, nil, env.rexBin(), append(rexScope([]string{"block", "close"}, at.scope), at.Pane)...)
	return err
}
