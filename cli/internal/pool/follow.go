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
	table, err := env.Procs(ctx)
	if err != nil {
		return err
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
			return s.PID == p.PID && !slices.ContainsFunc(idx.Sessions, func(other agents.Session) bool {
				return other.PID == s.PID && !other.Subagent && other.ID != s.ID
			})
		}
		for pid, seen := table[s.PID].PPID, 0; pid > 1 && seen < 64; pid, seen = table[pid].PPID, seen+1 {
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
			proc, ok := table[p.PID]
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
		removed := map[string]bool{}
		for _, r := range f.Removed {
			removed[r.ID] = true
		}
		// continues says which added session s came from, and whether across a fork: the nearest of the
		// sessions it came from that a person added or took off decides.
		//
		// What it records is the step to its immediate parent, which may be a session the daemon never
		// saw (a fork cleared before its first scan): from and fork describe that step, so a later
		// resume of the parent is found to be the same conversation, or a separate one, correctly.
		continues := func(s agents.Session) (from string, fork, ok bool) {
			links := agents.AncestorIDs(providers, env, s)
			for _, link := range links {
				if removed[link.ID] {
					return "", false, false
				}
				if added[link.ID] {
					return links[0].ID, links[0].Fork, true
				}
			}
			return "", false, false
		}
		for _, s := range idx.Sessions {
			if s.Subagent || added[s.ID] || removed[s.ID] {
				continue
			}
			// A session a shared process moved on to is the same conversation as the one it held.
			from, fork, ok := "", false, false
			if i := slices.IndexFunc(f.Processes, func(p SharedProcess) bool { return s.PID > 0 && holds(p, s) }); i >= 0 {
				from, ok = f.Processes[i].Session, true
				f.Processes[i].Session = s.ID
			} else {
				from, fork, ok = continues(s)
			}
			if ok {
				f.Agents = append(f.Agents, AddedAgent{ID: s.ID, Added: now, From: from, Fork: fork})
				added[s.ID], changed = true, true
			}
		}
		note() // the ones just added: a fork runs in a process of its own
		return changed
	}
	// Most scans change nothing: find that out on a copy, without taking the lock.
	probe := addedFile{Agents: slices.Clone(snapshot.Agents), Processes: slices.Clone(snapshot.Processes), Removed: snapshot.Removed}
	if !follow(&probe) {
		return nil
	}
	return updateAdded(home, follow)
}
