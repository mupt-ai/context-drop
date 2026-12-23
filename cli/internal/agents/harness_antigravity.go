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
	"time"

	_ "modernc.org/sqlite" // reads Antigravity CLI's conversation files
)

// antigravityProvider finds Antigravity CLI (`agy`) sessions through the
// presence lock each one holds, reads the conversation it writes as a SQLite
// file of protobuf steps and the state of its run from the summary Antigravity
// keeps of every conversation, and sends messages into the session's terminal
// pane. Antigravity CLI has no way to take a message from outside.
type antigravityProvider struct{}

func (antigravityProvider) Kind() string { return Antigravity }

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
			if p, ok := procs[h]; ok && commandBase(p.Command) == Antigravity {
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
			Agent: Antigravity, NativeID: id, PID: pid, TTY: proc.TTY, StartedAt: proc.Start,
			Status: StatusUnknown, Delivery: "unavailable (not in a tmux, herdr, or rex pane)",
		}
		if db := filepath.Join(home, "conversations", id+".db"); fileExists(db) {
			s.Transcript = db
			s.UpdatedAt = latest(modTime(db), modTime(db+"-wal"))
			if msgs, waiting, err := antigravityRead(ctx, db); err == nil {
				s.Status = antigravityStatus(ctx, home, id, waiting)
				for _, m := range msgs {
					if m.Role == "user" {
						s.Title = oneLine(m.Text, 200)
						break
					}
				}
			}
		}
		if loc, ok := locate(ctx, env, pid, proc.TTY); ok {
			s.Location = &loc
			s.Delivery = loc.describe()
		}
		s.ID = MakeID(Antigravity, id)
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

// Step types in an Antigravity conversation, and the field of a step that
// holds each one's content.
const (
	agyStepUser      = 14 // field 19: the prompt, as text at 19.2
	agyStepAssistant = 15 // field 20: reply text at 20.1, a tool call at 20.7
)

// agyStepWaiting is the state of a step that waits for the person to answer its
// permission prompt, as Antigravity's CortexStepStatus numbers it.
const agyStepWaiting = 9

func antigravityDB(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro&_pragma=busy_timeout(2000)")
}

// antigravityRead reads the conversation in a SQLite file, and whether a step
// of its latest turn waits for the person. Each row of its steps table is a
// protobuf message with no published schema, so only the fields known to hold a
// prompt, a reply, or a tool call are read; every other step is skipped.
func antigravityRead(ctx context.Context, path string) (msgs []Message, waiting bool, err error) {
	db, err := antigravityDB(path)
	if err != nil {
		return nil, false, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "select step_type, status, step_payload from steps order by idx")
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	defer rows.Close()
	pending := map[string]int{}
	for rows.Next() {
		var stepType, state int
		var payload []byte
		if err := rows.Scan(&stepType, &state, &payload); err != nil {
			return nil, false, err
		}
		msgs = antigravityStep(msgs, pending, stepType, payload)
		waiting = state == agyStepWaiting || waiting && stepType != agyStepUser
	}
	return msgs, waiting, rows.Err()
}

// antigravityStatus is the status of the session in conversation id. Antigravity
// keeps the state of each conversation's run in a summary beside the
// conversations; the steps themselves do not say, since between two of them a
// running turn has none unfinished. A run that waits at a permission prompt is
// still running there, so waiting, which the steps do say, makes it blocked.
func antigravityStatus(ctx context.Context, home, id string, waiting bool) string {
	db, err := antigravityDB(filepath.Join(home, "conversation_summaries.db"))
	if err != nil {
		return StatusUnknown
	}
	defer db.Close()
	var run string
	// A conversation has no summary until a moment after its first prompt.
	if err := db.QueryRowContext(ctx, "select status from conversation_summaries where conversation_id = ?", id).Scan(&run); err != nil {
		return StatusUnknown
	}
	switch run {
	case "CASCADE_RUN_STATUS_IDLE":
		return StatusIdle
	case "CASCADE_RUN_STATUS_RUNNING", "CASCADE_RUN_STATUS_BUSY", "CASCADE_RUN_STATUS_CANCELING":
		if waiting {
			return StatusBlocked
		}
		return StatusWorking
	}
	return StatusUnknown
}

// antigravityStep appends what one step says to msgs.
func antigravityStep(msgs []Message, pending map[string]int, stepType int, payload []byte) []Message {
	t := time.Time{}
	if secs, ok := pbGet(payload, 5, 1, 1); ok && secs.varnt > 0 {
		t = time.Unix(int64(secs.varnt), 0)
	}
	switch stepType {
	case agyStepUser:
		return appendMessage(msgs, "user", pbString(payload, 19, 2), t)
	case agyStepAssistant:
		msgs = appendMessage(msgs, "assistant", pbString(payload, 20, 1), t)
		body, _ := pbGet(payload, 20)
		fields, _ := pbFields(body.bytes)
		for _, f := range fields {
			if f.num != 7 {
				continue
			}
			name := pbString(f.bytes, 2)
			if name == "" {
				continue
			}
			msgs = appendTool(msgs, pending, pbString(f.bytes, 1), newTool(name, pbString(f.bytes, 3)), t)
		}
	}
	return msgs
}

func (antigravityProvider) Transcript(ctx context.Context, _ *Env, s Session) ([]Message, error) {
	if s.Transcript == "" {
		return nil, nil // nothing has been written yet
	}
	msgs, _, err := antigravityRead(ctx, s.Transcript)
	return msgs, err
}

// Send types the message into Antigravity's pane. By default Antigravity
// queues a message submitted while it works until the whole turn ends; Alt+M
// then sends the queued messages on at its next model call, and the turn goes
// on. Alt+M does nothing when nothing is queued.
func (antigravityProvider) Send(ctx context.Context, env *Env, s Session, text string, opts SendOptions) error {
	if s.Location == nil {
		return fmt.Errorf("antigravity session %s is not in a tmux, herdr, or rex pane; Antigravity CLI takes messages only from its own terminal", s.ID)
	}
	return typeMessage(ctx, env, s, text, opts, "alt+m")
}
