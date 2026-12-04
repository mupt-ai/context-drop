package pool

import (
	"context"
	"slices"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// Follow keeps a shared agent shared when its session changes. A person shares a session by its ID,
// and the same work can come to have another:
//
//   - An agent takes a new session without ending: Claude Code's /clear starts a conversation with a
//     new ID in the same process. So the process of every added session that is running is noted
//     (`share` notes it at once; here it is noted for one shared earlier, or resumed in a new
//     process), and whatever session a noted process holds now is added. A command that starts an
//     agent itself notes its own process, and the agent it started is added.
//   - A session is forked, or resumed into a new ID, in another terminal. Where the agent records
//     what a session came from (agents.Lineage), one that continues an added session is added.
//
// Each is added as if the person had added it, with the session it came from and whether it is a
// fork: a fork starts on the network, and from then on is taken on and off it as a conversation of
// its own. A session a person took off is never put back, nor is anything that continues it; a
// process that has ended is forgotten.
//
// On a machine with nothing added it reads the file and returns, and it writes only what changed.
func Follow(ctx context.Context, env *agents.Env, providers []agents.Provider, idx agents.Index, home string, now time.Time) error {
	snapshot, err := loadAddedFile(home)
	if err != nil || len(snapshot.Agents)+len(snapshot.Processes) == 0 {
		return err
	}
	// Use discovery's process snapshot (discTable) to attribute discovered sessions
	// to their launcher/holder ancestry, so PID reuse or quick exits between
	// discovery and Follow cannot misattribute or drop an already-discovered session.
	// Read a fresh process snapshot *after* loading shared.json (liveTable) solely
	// to prune exited processes, so a `context-drop <agent>` launcher that started
	// while discovery was in flight is not pruned as dead.
	discTable, err := env.Procs(ctx)
	if err != nil {
		return err
	}
	liveTable, err := env.FreshProcs(ctx)
	if err != nil {
		return err
	}
	inSnapshot := func(p SharedProcess) bool {
		return slices.ContainsFunc(snapshot.Processes, func(q SharedProcess) bool {
			return sameProcess(q, p.PID, p.Started)
		})
	}
	// agentPIDs are the processes that are themselves an agent's.
	agentPIDs := map[int]bool{}
	for _, s := range idx.Sessions {
		if !s.Subagent && s.PID > 0 {
			agentPIDs[s.PID] = true
		}
	}
	// holds reports whether the followed process p holds session s. An agent's own process holds the
	// one conversation it runs. A launcher holds the agent it started: the nearest session below it.
	// Neither holds an agent that a shared agent starts in turn, from its shell say: that one is not
	// the same work, and nobody added it.
	holds := func(p SharedProcess, s agents.Session) bool {
		if !p.Launcher {
			proc, ok := discTable[p.PID]
			if !ok || !sameProcess(p, proc.PID, proc.Start) {
				return false
			}
			return s.PID == p.PID && !slices.ContainsFunc(idx.Sessions, func(other agents.Session) bool {
				return other.PID == s.PID && !other.Subagent && other.ID != s.ID
			})
		}
		if proc, ok := discTable[p.PID]; !ok || !sameProcess(p, proc.PID, proc.Start) {
			return false
		}
		for pid, seen := discTable[s.PID].PPID, 0; pid > 1 && seen < 64; pid, seen = discTable[pid].PPID, seen+1 {
			if pid == p.PID {
				return true
			}
			if agentPIDs[pid] {
				return false
			}
		}
		return false
	}
	follow := func(f *addedFile) bool {
		changed := false
		f.Processes = slices.DeleteFunc(f.Processes, func(p SharedProcess) bool {
			if !inSnapshot(p) {
				// Added concurrently after snapshot was read; leave it for the next scan
				// even if liveTable still shows an older occupant of the reused PID.
				return false
			}
			proc, ok := liveTable[p.PID]
			gone := !ok || !sameProcess(p, proc.PID, proc.Start)
			changed = changed || gone
			return gone
		})
		f.Stopped = slices.DeleteFunc(f.Stopped, func(p SharedProcess) bool {
			proc, ok := liveTable[p.PID]
			gone := !ok || !sameProcess(p, proc.PID, proc.Start)
			changed = changed || gone
			return gone
		})
		added := map[string]bool{}
		for _, a := range f.Agents {
			added[a.ID] = true
		}
		// note follows the process of each added session that is running, and says which session it holds.
		note := func() {
			for _, s := range idx.Sessions {
				if !added[s.ID] {
					continue
				}
				proc, ok := agents.Holder(ctx, env, idx, s)
				if !ok {
					continue
				}
				i := slices.IndexFunc(f.Processes, func(p SharedProcess) bool { return sameProcess(p, proc.PID, proc.Start) })
				switch {
				case i < 0:
					f.Processes = append(f.Processes, SharedProcess{PID: proc.PID, Started: proc.Start, Added: now, Session: s.ID})
					changed = true
				case f.Processes[i].Session != s.ID:
					f.Processes[i].Session = s.ID
					changed = true
				}
			}
		}
		note()
		removed := map[string]time.Time{}
		for _, r := range f.Removed {
			removed[r.ID] = r.Removed
		}
		// continues gives the sessions s came from back to the nearest one a person added, as rows to
		// add: s itself and every session between it and that one, each with its own step (a /clear or
		// a fork). The ones between are sessions the daemon never saw, such as a fork cleared before its
		// first scan; recording them keeps one conversation one, whichever of its IDs is unshared later
		// or resumed. Nothing is returned when the nearest such session was taken off, or there is none.
		continues := func(s agents.Session) []AddedAgent {
			links := agents.AncestorIDs(providers, env, s)
			for k, link := range links {
				if _, takenOff := removed[link.ID]; takenOff {
					return nil
				}
				if !added[link.ID] {
					continue
				}
				rows := []AddedAgent{{ID: s.ID, Added: now, From: links[0].ID, Fork: links[0].Fork}}
				for i := 0; i < k; i++ {
					rows = append(rows, AddedAgent{ID: links[i].ID, Added: now, From: links[i+1].ID, Fork: links[i+1].Fork})
				}
				return rows
			}
			return nil
		}
		for _, s := range idx.Sessions {
			if s.Subagent || added[s.ID] {
				continue
			}
			i := slices.IndexFunc(f.Processes, func(p SharedProcess) bool { return s.PID > 0 && holds(p, s) })
			if removedAt, takenOff := removed[s.ID]; takenOff {
				// A session taken off stays off unless a person explicitly resumed it
				// under a launcher (`context-drop <agent>`) started afterwards.
				// Any such launcher holding it counts, not only the first process that does: an older
				// launcher above it, or one left over, does not keep the newer one's resume off.
				i = slices.IndexFunc(f.Processes, func(p SharedProcess) bool {
					return p.Launcher && p.Added.After(removedAt) && s.PID > 0 && holds(p, s)
				})
				if i < 0 {
					continue
				}
				delete(removed, s.ID)
				f.Removed = slices.DeleteFunc(f.Removed, func(r RemovedAgent) bool { return r.ID == s.ID })
			}
			// A session a shared process moved on to is the same conversation as the one it held.
			var rows []AddedAgent
			if i >= 0 {
				rows = []AddedAgent{{ID: s.ID, Added: now, From: f.Processes[i].Session}}
				f.Processes[i].Session = s.ID
			} else {
				rows = continues(s)
			}
			for _, row := range rows {
				if _, takenOff := removed[row.ID]; !added[row.ID] && !takenOff {
					f.Agents = append(f.Agents, row)
					added[row.ID], changed = true, true
				}
			}
		}
		note() // the ones just added: a fork runs in a process of its own
		return changed
	}
	// Most scans change nothing: find that out on a copy, without taking the lock.
	probe := addedFile{Agents: slices.Clone(snapshot.Agents), Processes: slices.Clone(snapshot.Processes), Removed: snapshot.Removed, Stopped: slices.Clone(snapshot.Stopped)}
	if !follow(&probe) {
		return nil
	}
	return updateAdded(home, follow)
}
