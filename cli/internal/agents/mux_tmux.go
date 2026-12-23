package agents

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
)

// tmuxMux drives tmux. Panes are found by terminal, which tmux reports for
// every pane, so an agent is located whichever process tree started it.
type tmuxMux struct{}

// tmuxDefaultSession holds the windows `start` opens when no place is named.
const tmuxDefaultSession = "context-drop"

func (tmuxMux) open(ctx context.Context, env *Env, at Placement, dir, label string, argv []string) (Location, error) {
	tmux := env.Bin("tmux")
	report := []string{"-c", dir, "-P", "-F", "#{pane_id}\t#{session_name}\t#{window_index}", "--"}
	var out []byte
	var err error
	if at.Window != "" || at.Pane != "" {
		out, err = env.Run(ctx, nil, tmux, append(append([]string{"split-window", "-h", "-t", tmuxTarget(at)}, report...), argv...)...)
	} else {
		session := firstNonEmpty(at.Session, tmuxDefaultSession)
		window := append([]string{"-n", tmuxLiteral(label)}, report...)
		out, err = env.Run(ctx, nil, tmux, append(append([]string{"new-window", "-t", session + ":"}, window...), argv...)...)
		if err != nil && at.Session == "" {
			// No context-drop session yet: create it with the agent as its first window.
			out, err = env.Run(ctx, nil, tmux, append(append([]string{"new-session", "-d", "-s", session}, window...), argv...)...)
		}
	}
	if err != nil {
		return Location{}, err
	}
	f := strings.Split(strings.TrimSpace(string(out)), "\t")
	if f[0] == "" {
		return Location{}, fmt.Errorf("tmux did not report the new pane")
	}
	loc := Location{Mux: MuxTmux, Pane: f[0]}
	if len(f) == 3 {
		loc.Session, loc.Window = f[1], f[2]
	}
	// The pane closes when the agent ends, and with it a window it has to itself, even where the user's
	// tmux keeps the panes of ended commands (remain-on-exit) for their own work. A tmux from before pane
	// options (3.0) refuses, and keeps its own setting.
	_, _ = env.Run(ctx, nil, tmux, "set-option", "-p", "-t", loc.Pane, "remain-on-exit", "off")
	return loc, nil
}

// tmuxLiteral keeps tmux from reading a window name as a format: it expands "#{...}" in one, and "##"
// is a "#".
func tmuxLiteral(s string) string { return strings.ReplaceAll(s, "#", "##") }

// sessions lists tmux's sessions. With no server running there are none.
func (tmuxMux) sessions(ctx context.Context, env *Env) ([]MuxSession, error) {
	out, err := env.Run(ctx, nil, env.Bin("tmux"), "list-sessions", "-F", "#{session_name}\t#{session_id}")
	if err != nil {
		if msg := err.Error(); strings.Contains(msg, "no server running") || strings.Contains(msg, "error connecting") {
			return nil, nil
		}
		return nil, err
	}
	var sessions []MuxSession
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if name, id, _ := strings.Cut(line, "\t"); name != "" {
			sessions = append(sessions, MuxSession{Name: name, ID: id})
		}
	}
	return sessions, nil
}

// tmuxTarget turns a placement into a tmux target: a pane ID or full target
// is used as is, otherwise "SESSION:WINDOW.PANE" with the parts given.
func tmuxTarget(at Placement) string {
	if strings.HasPrefix(at.Pane, "%") || strings.ContainsAny(at.Pane, ":.") {
		return at.Pane
	}
	if at.Session == "" && at.Pane == "" && (strings.HasPrefix(at.Window, "@") || strings.Contains(at.Window, ":")) {
		return at.Window
	}
	target := at.Session + ":" + at.Window
	if at.Pane != "" {
		target += "." + at.Pane
	}
	return target
}

func (tmuxMux) locate(ctx context.Context, env *Env, _ int, tty string) (Location, bool) {
	if tty == "" {
		return Location{}, false
	}
	loc, ok := env.tmuxPanes(ctx)[tty]
	return loc, ok
}

// tmuxPanes maps each tmux pane's terminal to the pane.
func (e *Env) tmuxPanes(ctx context.Context) map[string]Location {
	e.tmuxOnce.Do(func() {
		e.tmux = map[string]Location{}
		out, err := e.Run(ctx, nil, e.Bin("tmux"), "list-panes", "-a", "-F",
			"#{pane_id}\t#{pane_tty}\t#{session_name}\t#{window_index}\t#{window_id}\t#{window_name}\t#{pane_index}")
		if err != nil {
			return
		}
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Split(strings.TrimSpace(line), "\t")
			if len(f) < 2 {
				continue
			}
			loc := Location{Mux: MuxTmux, Pane: f[0]}
			if len(f) == 7 {
				// The window name names the window, so it is a window alias, not the pane's label.
				loc.Session, loc.Window = f[2], f[3]
				loc.aliases = [3][]string{nil, {f[4], f[5]}, {f[6]}}
			}
			e.tmux[f[1]] = loc
		}
	})
	return e.tmux
}

func (tmuxMux) capture(ctx context.Context, env *Env, at Location, lines int) (string, error) {
	args := []string{"capture-pane", "-p", "-J", "-t", at.Pane}
	if lines > 0 {
		args = append(args, "-S", "-"+strconv.Itoa(lines))
	}
	out, err := env.Run(ctx, nil, env.Bin("tmux"), args...)
	return string(out), err
}

func (tmuxMux) screen(ctx context.Context, env *Env, at Location) (string, error) {
	out, err := env.Run(ctx, nil, env.Bin("tmux"), "capture-pane", "-p", "-e", "-t", at.Pane)
	return string(out), err
}

// paste loads text into a tmux buffer of its own from stdin, so no argument limit applies, and pastes it
// with the bracketed paste marks when the program in the pane turned them on (-p). The buffer is deleted
// once pasted (-d).
func (tmuxMux) paste(ctx context.Context, env *Env, at Location, text string) error {
	if at.Pane == "" {
		return fmt.Errorf("session is not running in a tmux pane")
	}
	tmux := env.Bin("tmux")
	buffer := fmt.Sprintf("cdrop-%d-%d", os.Getpid(), tmuxBuffers.Add(1))
	if _, err := env.Run(ctx, []byte(text), tmux, "load-buffer", "-b", buffer, "-"); err != nil {
		return err
	}
	if _, err := env.Run(ctx, nil, tmux, "paste-buffer", "-p", "-d", "-b", buffer, "-t", at.Pane); err != nil {
		_, _ = env.Run(ctx, nil, tmux, "delete-buffer", "-b", buffer)
		return err
	}
	return nil
}

// tmuxBuffers numbers the buffers paste loads, so sends at once never share one.
var tmuxBuffers atomic.Int64

func (tmuxMux) press(ctx context.Context, env *Env, at Location, key string) error {
	name := map[string]string{
		"enter": "Enter", "escape": "Escape", "up": "Up", "down": "Down", "tab": "Tab",
		"ctrl+c": "C-c", "shift+left": "S-Left", "shift+right": "S-Right", "ctrl+]": "C-]", "alt+m": "M-m",
	}[key]
	if name == "" {
		return fmt.Errorf("unsupported key %q", key)
	}
	_, err := env.Run(ctx, nil, env.Bin("tmux"), "send-keys", "-t", at.Pane, name)
	return err
}

func (tmuxMux) close(ctx context.Context, env *Env, at Location) error {
	_, err := env.Run(ctx, nil, env.Bin("tmux"), "kill-pane", "-t", at.Pane)
	return err
}
