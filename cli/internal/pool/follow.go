package pool

import (
	"context"
	"slices"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// Follow keeps a shared agent shared when its session changes. A person shares a session by its ID,
// and an agent can take a new one without ending: Claude Code's /clear starts a conversation with a
// new ID in the same process. So the process of every added session that is running is noted (`share`
// notes it at once; here it is noted for one shared earlier, or resumed in a new process), and
// whatever session a noted process holds now is added, as if the person had added it. A process that
// has ended is forgotten.
//
// On a machine with nothing added it reads the file and returns, and it writes only what changed.
func Follow(ctx context.Context, env *agents.Env, idx agents.Index, home string, now time.Time) error {
	snapshot, err := loadAddedFile(home)
	if err != nil || len(snapshot.Agents)+len(snapshot.Processes) == 0 {
		return err
	}
	table, err := env.Procs(ctx)
	if err != nil {
		return err
	}
	// holds reports whether the followed process p is the one session s runs in, or one that started it.
	holds := func(p SharedProcess, s agents.Session) bool {
		if s.PID == p.PID {
			// Its own process, as long as that still holds a single conversation.
			return !slices.ContainsFunc(idx.Sessions, func(other agents.Session) bool {
				return other.PID == s.PID && !other.Subagent && other.ID != s.ID
			})
		}
		for pid, seen := table[s.PID].PPID, 0; pid > 1 && seen < 64; pid, seen = table[pid].PPID, seen+1 {
			if pid == p.PID {
				return true
			}
		}
		return false
	}
	follow := func(f *addedFile) bool {
		changed := false
		f.Processes = slices.DeleteFunc(f.Processes, func(p SharedProcess) bool {
			proc, ok := table[p.PID]
			gone := !ok || !sameProcess(p, proc.PID, proc.Start)
			changed = changed || gone
			return gone
		})
		added := map[string]bool{}
		for _, a := range f.Agents {
			added[a.ID] = true
		}
		for _, s := range idx.Sessions {
			if !added[s.ID] {
				continue
			}
			proc, ok := agents.Holder(ctx, env, idx, s)
			if ok && !slices.ContainsFunc(f.Processes, func(p SharedProcess) bool { return sameProcess(p, proc.PID, proc.Start) }) {
				f.Processes = append(f.Processes, SharedProcess{PID: proc.PID, Started: proc.Start, Added: now})
				changed = true
			}
		}
		for _, s := range idx.Sessions {
			if s.Subagent || s.PID <= 0 || added[s.ID] {
				continue
			}
			if slices.ContainsFunc(f.Processes, func(p SharedProcess) bool { return holds(p, s) }) {
				f.Agents = append(f.Agents, AddedAgent{ID: s.ID, Added: now})
				added[s.ID], changed = true, true
			}
		}
		return changed
	}
	// Most scans change nothing: find that out on a copy, without taking the lock.
	probe := addedFile{Agents: slices.Clone(snapshot.Agents), Processes: slices.Clone(snapshot.Processes)}
	if !follow(&probe) {
		return nil
	}
	return updateAdded(home, follow)
}
