package agents

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
	_ "modernc.org/sqlite" // reads Antigravity CLI's conversation files
)

// antigravityProvider finds Antigravity CLI (`agy`) sessions through the
// presence lock each one holds, reads the conversation it writes as a SQLite
// file of protobuf steps and the state of its run from the summary Antigravity
// keeps of every conversation, and sends messages into the session's terminal
// pane. Antigravity CLI has no way to take a message from outside.
type antigravityProvider struct{ fileTranscript }

func (antigravityProvider) Kind() string { return agentapi.Antigravity }

func (e *Env) antigravityHome() string {
	return e.path(".gemini", "antigravity-cli")
}

func (antigravityProvider) Discover(ctx context.Context, env *Env) ([]Session, error) {
	home := env.antigravityHome()
	locks, _ := filepath.Glob(filepath.Join(home, "presence", "*.lock"))
	if len(locks) == 0 {
		return nil, nil
	}
	held, err := env.OpenFiles(ctx, locks)
	if err != nil {
		return nil, err
	}
	procs, _ := env.Procs(ctx)
	sort.Strings(locks)
	var sessions []Session
	var pids []int
	for _, lock := range locks {
		holders := held[lock]
		if len(holders) == 0 {
			// lsof may report the resolved path.
			if resolved, err := filepath.EvalSymlinks(lock); err == nil {
				holders = held[resolved]
			}
		}
		// A lock outlives its session; only one a running agy holds is live.
		pid := 0
		sort.Ints(holders)
		for _, h := range holders {
			if p, ok := procs[h]; ok && commandBase(p.Command) == agentapi.Antigravity {
				pid = h
				break
			}
		}
		if pid == 0 {
			continue
		}
		id := strings.TrimSuffix(filepath.Base(lock), ".lock")
		proc := procs[pid]
		s := Session{
			Agent: agentapi.Antigravity, NativeID: id, PID: pid, TTY: proc.TTY, StartedAt: proc.Start,
			Status: agentapi.StatusUnknown, Delivery: "unavailable (not in a tmux, herdr, or rex pane)",
		}
		if db := filepath.Join(home, "conversations", id+".db"); fileExists(db) {
			s.Transcript = db
			s.UpdatedAt = latest(modTime(db), modTime(db+"-wal"))
			s.Title = oneLine(firstPrompt(s), 200)
			s.Status = antigravityStatus(ctx, home, id, antigravityWaiting(ctx, db))
		}
		if loc, ok := locate(ctx, env, pid, proc.TTY); ok {
			s.Location = &loc
			s.Delivery = loc.describe()
		}
		s.ID = agentapi.MakeID(agentapi.Antigravity, id)
		sessions = append(sessions, s)
		pids = append(pids, pid)
	}
	if len(pids) > 0 {
		cwds, _ := env.Cwds(ctx, pids)
		for i := range sessions {
			sessions[i].Cwd = cwds[sessions[i].PID]
		}
	}
	return sessions, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func antigravityDB(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro&_pragma=busy_timeout(2000)")
}

// antigravityWaiting reports whether a step since the last prompt waits for the person to answer its permission
// prompt. A step's type and state are numbered as Antigravity numbers them: a prompt is 14, and waiting is 9.
func antigravityWaiting(ctx context.Context, path string) (waiting bool) {
	db, err := antigravityDB(path)
	if err != nil {
		return false
	}
	defer db.Close()
	_ = db.QueryRowContext(ctx, `select exists (select 1 from steps where status = 9 and
		idx >= coalesce((select max(idx) from steps where step_type = 14), 0))`).Scan(&waiting)
	return waiting
}

// antigravityStatus is the status of the session in conversation id. Antigravity
// keeps the state of each conversation's run in a summary beside the
// conversations; the steps themselves do not say, since between two of them a
// running turn has none unfinished. A run that waits at a permission prompt is
// still running there, so waiting, which the steps do say, makes it blocked.
func antigravityStatus(ctx context.Context, home, id string, waiting bool) string {
	db, err := antigravityDB(filepath.Join(home, "conversation_summaries.db"))
	if err != nil {
		return agentapi.StatusUnknown
	}
	defer db.Close()
	var run string
	// A conversation has no summary until a moment after its first prompt.
	if err := db.QueryRowContext(ctx, "select status from conversation_summaries where conversation_id = ?", id).Scan(&run); err != nil {
		return agentapi.StatusUnknown
	}
	switch run {
	case "CASCADE_RUN_STATUS_IDLE":
		return agentapi.StatusIdle
	case "CASCADE_RUN_STATUS_RUNNING", "CASCADE_RUN_STATUS_BUSY", "CASCADE_RUN_STATUS_CANCELING":
		if waiting {
			return agentapi.StatusBlocked
		}
		return agentapi.StatusWorking
	}
	return agentapi.StatusUnknown
}

// Send types the message into Antigravity's pane. By default Antigravity
// queues a message submitted while it works until the whole turn ends; Alt+M
// then sends the queued messages on at its next model call, and the turn goes
// on. Alt+M does nothing when nothing is queued.
func (antigravityProvider) Send(ctx context.Context, env *Env, s Session, text string, _ SendOptions) (Delivery, error) {
	if s.Location == nil {
		return Delivery{}, fmt.Errorf("antigravity session %s is not in a tmux, herdr, or rex pane; Antigravity CLI takes messages only from its own terminal", s.ID)
	}
	return delivery(agentapi.DeliveryAntigravityTerminal, "", typeMessage(ctx, env, s, text, "alt+m"))
}
