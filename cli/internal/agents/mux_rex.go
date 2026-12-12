package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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

// rexDefaultSession holds the agents started with no place named that no other session is the place for, as
// tmuxDefaultSession does in tmux.
const rexDefaultSession = "context-drop"

func (rexMux) open(ctx context.Context, env *Env, at Placement, dir, label string, argv []string) (Location, error) {
	session, name := at.Session, at.Session
	if at.IsZero() {
		home, ok, err := rexHome(ctx, env, dir)
		switch {
		case err != nil:
			return Location{}, err
		case ok && home.ID == "":
			return rexNew(ctx, env, home.Name, dir, label, argv)
		case ok:
			session, name = home.ID, home.Name
		}
	}
	args := rexScope([]string{"run"}, session)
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
	loc := Location{Mux: MuxRex, Session: name, Window: created.WindowID, Pane: created.BlockIDs[0], Label: label, scope: session}
	if loc.scope == "" || loc.Window == "" {
		// Rex only finds a block outside the caller's session with -s, so
		// look up where a split placed by window or block alone landed. A split
		// also does not say which window it went into.
		if found, ok := rexFind(ctx, env, loc.Pane); ok {
			loc.Session, loc.Window, loc.scope = firstNonEmpty(name, found.Session), found.Window, found.scope
		}
	}
	if at.Window == "" && at.Pane == "" && loc.Window != "" {
		// `rex run` labels the block but not the new window, which would be "Window 1a2b3c4d" in the tab
		// bar. A split goes into a window someone else has, whose label stays theirs.
		_, _ = env.Run(ctx, nil, env.rexBin(), append(rexScope([]string{"window", "rename"}, loc.scope), loc.Window, label)...)
	}
	return loc, nil
}

// rexHome picks the session for an agent started in dir with no place named: the one labelled like the
// folder (folderNames), else the caller's own, else rexDefaultSession, which comes back without an ID when
// it has yet to be made. Not ok leaves the choice to Rex, which has one only for a caller inside a block:
// asked by anything else, such as the daemon that starts the agents the org asks for, it refuses as soon as
// there is more than one session to choose from.
func rexHome(ctx context.Context, env *Env, dir string) (MuxSession, bool, error) {
	inBlock := env.Getenv("REX_BLOCK") != ""
	sessions, err := rexMux{}.sessions(ctx, env)
	if err != nil {
		if inBlock {
			return MuxSession{}, false, nil
		}
		return MuxSession{}, false, fmt.Errorf("list the rex sessions: %w", err)
	}
	labelled := func(label string) (MuxSession, bool) {
		i := slices.IndexFunc(sessions, func(s MuxSession) bool { return strings.EqualFold(s.Name, label) })
		if i < 0 {
			return MuxSession{}, false
		}
		return sessions[i], true
	}
	for _, folder := range folderNames(dir, env.Home) {
		if s, ok := labelled(folder); ok {
			return s, true, nil
		}
	}
	if inBlock {
		return MuxSession{}, false, nil
	}
	if s, ok := labelled(rexDefaultSession); ok {
		return s, true, nil
	}
	return MuxSession{Name: rexDefaultSession}, true, nil
}

// rexNew makes a session whose first window runs argv.
func rexNew(ctx context.Context, env *Env, session, dir, label string, argv []string) (Location, error) {
	rex := env.rexBin()
	out, err := env.Run(ctx, nil, rex, append([]string{"new", session, "--cwd", dir, "--window", label, "--json", "--"}, argv...)...)
	if err != nil {
		return Location{}, err
	}
	var created struct {
		SessionID string `json:"session_id"`
		Windows   []struct {
			WindowID string   `json:"window_id"`
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if json.Unmarshal(out, &created) != nil || len(created.Windows) == 0 || len(created.Windows[0].BlockIDs) == 0 {
		return Location{}, fmt.Errorf("rex did not report the new session's block: %s", oneLine(string(out), 200))
	}
	loc := Location{Mux: MuxRex, Session: session, Window: created.Windows[0].WindowID, Pane: created.Windows[0].BlockIDs[0], Label: label, scope: created.SessionID}
	// `rex new` labels the window; the block is told apart by its own label, as one `rex run` opens is.
	_, _ = env.Run(ctx, nil, rex, "block", "rename", "-s", loc.scope, loc.Pane, label)
	return loc, nil
}

// sessions lists Rex's sessions, and like discovery starts no server to do it: one that is not running has none.
func (rexMux) sessions(ctx context.Context, env *Env) ([]MuxSession, error) {
	out, err := env.Run(ctx, nil, env.rexBin(), "--autostart=false", "--timeout=3s", "ls", "--json")
	if err != nil {
		if strings.Contains(err.Error(), "no Rex server is running") {
			return nil, nil
		}
		return nil, err
	}
	var list rexSessions
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("rex ls: %w", err)
	}
	sessions := make([]MuxSession, len(list.Sessions))
	for i, s := range list.Sessions {
		sessions[i] = MuxSession{Name: s.Label, ID: s.SessionID}
	}
	return sessions, nil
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
		for _, b := range rexBlocks(ctx, env, s.SessionID) {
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

func rexBlocks(ctx context.Context, env *Env, session string) []rexBlock {
	out, err := env.Run(ctx, nil, env.rexBin(), "--autostart=false", "--timeout=3s", "block", "ls", "-s", session, "--json")
	if err != nil {
		return nil
	}
	var list struct {
		Blocks []rexBlock `json:"blocks"`
	}
	_ = json.Unmarshal(out, &list)
	return list.Blocks
}

func (rexMux) locate(ctx context.Context, env *Env, pid int, _ string) (Location, bool) {
	return ancestorPane(ctx, env, pid, env.rexPanes(ctx))
}

// rexPane is one block and the processes Rex reports for it.
type rexPane struct {
	SessionID  string `json:"session_id"`
	Session    string `json:"session"`
	BlockID    string `json:"block_id"`
	Label      string `json:"label"`
	WindowID   string `json:"window_id"`
	Child      int    `json:"child"`
	Foreground int    `json:"foreground"`
}

// rexScanScript lists every block of every session with its processes, over the one connection
// `rex do` opens. A session has to be attached before its blocks can be asked anything, and a
// block with no process method (one that is not a terminal) is listed without PIDs.
const rexScanScript = `local blocks = {}
local sessions = rex.call("session.list", {})
for _, s in ipairs(sessions and sessions.sessions or {}) do
  if rex.call("session.attach", {session_id = s.session_id}) then
    local list = rex.call("session.list_blocks", {session_id = s.session_id})
    for _, b in ipairs(list and list.blocks or {}) do
      local p = rex.call("block.method", {session_id = s.session_id, block_id = b.block_id, method = "process"}) or {}
      blocks[#blocks + 1] = {
        session_id = s.session_id, session = s.label, block_id = b.block_id, label = b.label, window_id = b.window_id,
        child = p.child and p.child.pid, foreground = p.foreground and p.foreground.pid,
      }
    end
  end
end
return {blocks = blocks}`

// rexScan reads every block in one rex command. Not ok means this Rex could not run the script, and
// the blocks have to be read a command each (rexScanEach).
func rexScan(ctx context.Context, e *Env) (panes []rexPane, ok bool) {
	out, err := e.Run(ctx, nil, e.rexBin(), "--autostart=false", "--timeout=3s", "do", "-e", rexScanScript)
	if err != nil {
		// A server that is not there, or too slow to answer, has nothing to gain from thirty more
		// commands asking the same.
		msg := err.Error()
		gone := ctx.Err() != nil || strings.Contains(msg, "is not running") || strings.Contains(msg, "no Rex server is running") || strings.Contains(msg, "timed out") || strings.Contains(msg, "deadline exceeded")
		return nil, gone
	}
	var result struct {
		Blocks json.RawMessage `json:"blocks"`
	}
	if json.Unmarshal(out, &result) != nil || len(result.Blocks) == 0 {
		return nil, false
	}
	if strings.TrimSpace(string(result.Blocks)) == "{}" {
		return nil, true // an empty Lua table prints as an object
	}
	if json.Unmarshal(result.Blocks, &panes) != nil {
		return nil, false
	}
	return panes, true
}

// rexScanEach reads the blocks with a rex command for the sessions, one for each session and one for
// each block: what a Rex too old to run rexScanScript leaves.
func rexScanEach(ctx context.Context, e *Env) []rexPane {
	rex := e.rexBin()
	out, err := e.Run(ctx, nil, rex, "--autostart=false", "--timeout=3s", "ls", "--json")
	if err != nil {
		return nil
	}
	var sessions rexSessions
	if json.Unmarshal(out, &sessions) != nil {
		return nil
	}
	var panes []rexPane
	for _, s := range sessions.Sessions {
		for _, b := range rexBlocks(ctx, e, s.SessionID) {
			raw, err := e.Run(ctx, nil, rex, "--autostart=false", "--timeout=3s", "block", "call", "process", "-s", s.SessionID, "-b", b.BlockID)
			if err != nil {
				continue
			}
			var info struct {
				Child      struct{ PID int } `json:"child"`
				Foreground struct{ PID int } `json:"foreground"`
			}
			if json.Unmarshal(raw, &info) != nil {
				continue
			}
			panes = append(panes, rexPane{SessionID: s.SessionID, Session: s.Label, BlockID: b.BlockID, Label: b.Label, WindowID: b.WindowID,
				Child: info.Child.PID, Foreground: info.Foreground.PID})
		}
	}
	return panes
}

// rexPanes maps the processes of every rex block in every session (its shell
// and foreground process) to the block.
func (e *Env) rexPanes(ctx context.Context) map[int]Location {
	e.rexOnce.Do(func() {
		e.rex = map[int]Location{}
		panes, ok := rexScan(ctx, e)
		if !ok {
			panes = rexScanEach(ctx, e)
		}
		for _, p := range panes {
			loc := Location{Mux: MuxRex, Session: firstNonEmpty(p.Session, p.SessionID), Window: p.WindowID, Pane: p.BlockID, Label: p.Label,
				scope: p.SessionID, aliases: [3][]string{{p.SessionID}, nil, nil}}
			for _, pid := range []int{p.Child, p.Foreground} {
				if pid > 0 {
					e.rex[pid] = loc
				}
			}
		}
	})
	return e.rex
}

func (rexMux) capture(ctx context.Context, env *Env, at Location, lines int) (string, error) {
	// Rex always returns the entire scrollback.
	out, err := env.Run(ctx, nil, env.rexBin(), append(rexScope([]string{"capture"}, at.scope), "-b", at.Pane, "--trim")...)
	return string(out), err
}

// paste sends text to the block as a paste event, read from stdin so no argument limit applies. Rex
// adds the bracketed paste marks when the program in the block turned them on, as a terminal does for
// a paste from the clipboard.
func (rexMux) paste(ctx context.Context, env *Env, at Location, text string) error {
	session := rexSessionOf(ctx, env, at)
	if session == "" {
		return fmt.Errorf("rex block %s is in no session", at.Pane)
	}
	req, err := json.Marshal(map[string]any{"block_id": at.Pane, "event": map[string]any{"type": "paste", "payload": map[string]string{"text": text}}})
	if err != nil {
		return err
	}
	_, err = env.Run(ctx, req, env.rexBin(), "api", "call", "block.event", "-", "-s", session)
	return err
}

func (rexMux) press(ctx context.Context, env *Env, at Location, key string) error {
	_, err := env.Run(ctx, nil, env.rexBin(), append(rexScope([]string{"send-key"}, rexSessionOf(ctx, env, at)), "-b", at.Pane, key)...)
	return err
}

// rexSessionOf is the session that holds at's block. Rex finds a block outside the caller's session only
// in its own session, which a location read back from a file does not keep, so it is looked up; empty
// when no session holds the block.
func rexSessionOf(ctx context.Context, env *Env, at Location) string {
	if at.scope != "" {
		return at.scope
	}
	found, _ := rexFind(ctx, env, at.Pane)
	return found.scope
}

func (rexMux) close(ctx context.Context, env *Env, at Location) error {
	_, err := env.Run(ctx, nil, env.rexBin(), append(rexScope([]string{"block", "close"}, at.scope), at.Pane)...)
	return err
}
