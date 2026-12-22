package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

func newStopCommand() *cobra.Command {
	var o stopOptions
	cmd := &cobra.Command{
		Use:   "stop [TARGET...]",
		Short: "Stop agents",
		Long: "Stop the named sessions, or with --all every live top-level session that matches the filters (never the\n" +
			"session running this command).\n\n" +
			"A session in a pane that `cdrop start` opened for it has that pane closed. Any other session gets\n" +
			"SIGTERM, so a pane you opened yourself keeps its shell. A process that serves several sessions (a Codex\n" +
			"app-server, `opencode serve`) is never signalled. Sessions that are working or blocked, and your own\n" +
			"session, are refused unless --force is given. Subagents cannot be stopped on their own.\n\n" +
			"An agent that another agent started may stop itself once its work is done (its own ID, or `me` from\n" +
			"the MCP stop tool), which closes the tab opened for it. One whose starter on this machine has ended\n" +
			"is stopped by the daemon once it has been idle a while.\n\n" +
			"An org ID such as laptop/cc-1a2b3c4d stops an agent on another machine, and --all --machine NAME that\n" +
			"machine's shared top-level agents (--agent narrows them). That machine stops them the same way, if it\n" +
			"lets this one start agents on it (setup --allow-start): whoever may start an agent there may stop one.",
		Example: "  cdrop stop cc-1a2b3c4d\n" +
			"  cdrop stop laptop/cc-1a2b3c4d\n" +
			"  cdrop stop --all --machine laptop --agent codex",
		RunE: func(cmd *cobra.Command, args []string) error {
			o.targets = args
			results, err := stopAgents(cmd.Context(), o)
			if err != nil {
				return err
			}
			failed := 0
			for _, r := range results {
				switch {
				case r.Error != nil:
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", r.ID, r.Error.Message)
					failed++
				case !r.Stopped:
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s, but it is still running after %s\n", r.ID, r.How, o.timeout)
					failed++
				default:
					fmt.Fprintf(cmd.OutOrStdout(), "stopped %s (%s)%s\n", r.ID, r.How, r.CleanupText())
					if r.WorktreeError != "" {
						failed++
					}
				}
			}
			if failed > 0 {
				if o.removeWorktree {
					return fmt.Errorf("%d of %d stop or cleanup requests did not complete", failed, len(results))
				}
				return fmt.Errorf("%d of %d sessions were not stopped", failed, len(results))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&o.all, "all", false, "stop every live top-level session that matches the filters")
	cmd.Flags().StringVar(&o.machine, "machine", "", "with --all, stop the agents this machine in the org shares, if it lets this one start agents (setup --allow-start)")
	cmd.Flags().BoolVar(&o.removeWorktree, "remove-worktree", false, "after stopping, remove its managed worktree (with --force, discard dirty edits)")
	cmd.Flags().BoolVar(&o.force, "force", false, "also stop sessions that are working or blocked, or your own")
	cmd.Flags().DurationVar(&o.timeout, "timeout", pool.StopWait, "how long to wait for each session to end")
	o.filter.register(cmd, "with --all, only stop")
	return cmd
}

// stopOptions are what `cdrop stop` takes.
type stopOptions struct {
	// targets are sessions on this machine, or org IDs such as laptop/cc-1a2b3c4d for agents on others.
	targets []string
	// all stops every top-level session that matches filter instead, here or on machine.
	all            bool
	machine        string
	filter         sessionFilter
	removeWorktree bool
	force          bool
	timeout        time.Duration
}

// stopAgents stops sessions on this machine and agents on the org's other machines, waits for them to
// end, and returns each one's outcome in the order asked. The error is for a request that stopped nothing.
func stopAgents(ctx context.Context, o stopOptions) ([]pool.StopResult, error) {
	if o.all == (len(o.targets) > 0) {
		return nil, fmt.Errorf("name sessions to stop, or pass --all (with filters to narrow it)")
	}
	if (o.filter.set() || o.machine != "") && !o.all {
		return nil, fmt.Errorf("--machine, --agent, --in, --session, --window, and --pane need --all")
	}
	env, _, idx, err := discover(ctx)
	if err != nil {
		return nil, err
	}
	if pool.Task(ctx) == "" {
		ctx, err = taskFromIndex(ctx, false, env, idx)
		if err != nil {
			return nil, err
		}
		idx.Sessions = visibleSessions(ctx, idx.Sessions)
	}
	// Each target is a session here (local) or an agent the org reaches (remote); results keep their order.
	type target struct {
		local  agents.Session
		remote string
	}
	var targets []target
	var m pool.Membership
	switch {
	case o.machine != "":
		if m, err = orgMembership(); err != nil {
			return nil, err
		}
		if o.machine != m.Machine {
			if o.filter.byPlace() {
				return nil, fmt.Errorf("--in, --session, --window, and --pane pick sessions on this machine; on %s, narrow --all with --agent", o.machine)
			}
			sel := pool.Selector{Machine: o.machine, Kind: strings.ToLower(o.filter.agent)}
			return stopRemote(ctx, m, pool.StopRequest{Target: sel, Force: o.force, RemoveWorktree: o.removeWorktree, Timeout: &o.timeout, Agent: selfID(ctx, env, idx)})
		}
		fallthrough
	case o.all:
		for _, s := range withoutSelf(ctx, env, idx, topLevel(o.filter.apply(ctx, env, idx.Sessions))) {
			targets = append(targets, target{local: s})
		}
		if len(targets) == 0 {
			return nil, errNoGroup
		}
	default:
		for _, arg := range o.targets {
			joinedAs, machine, session, isOrg, err := orgID(arg)
			if err != nil {
				return nil, err
			}
			if isOrg && machine != joinedAs.Machine {
				m = joinedAs
				targets = append(targets, target{remote: arg})
				continue
			}
			if isOrg {
				arg = session
			}
			s, err := idx.Resolve(arg)
			if err != nil {
				return nil, err
			}
			targets = append(targets, target{local: s})
		}
	}
	results := make([]pool.StopResult, len(targets))
	// The other machines stop theirs, and wait for them, while this one does.
	var remote sync.WaitGroup
	me := selves(ctx, env, idx)
	waiting := map[int]agents.StopAction{}
	for i, t := range targets {
		if t.remote != "" {
			remote.Add(1)
			go func() {
				defer remote.Done()
				got, err := stopRemote(ctx, m, pool.StopRequest{Target: pool.Selector{ID: t.remote}, Force: o.force, RemoveWorktree: o.removeWorktree, Timeout: &o.timeout, Agent: selfID(ctx, env, idx)})
				switch {
				case err != nil:
					results[i] = pool.StopResult{ID: t.remote, Error: pool.AsError(err)}
				case len(got) != 1:
					results[i] = pool.StopResult{ID: t.remote, Error: pool.Errorf("failed", "the org's server did not say what became of it")}
				default:
					results[i] = got[0]
				}
			}()
			continue
		}
		results[i].ID = t.local.ID
		action, err := stopOne(ctx, env, t.local, me[t.local.ID], o)
		if err != nil {
			results[i].Error = pool.AsError(err)
			continue
		}
		results[i].How = action.How
		waiting[i] = action
	}
	// Issue every local stop before worktree removal or waiting for a process.
	deadline := time.Now().Add(o.timeout)
	for i, action := range waiting {
		if action.Exited {
			results[i].Stopped = true
			results[i].FinishWorktree(ctx, env, action, o.removeWorktree, o.force)
			delete(waiting, i)
		}
	}
	for len(waiting) > 0 {
		scan, _, idx, err := discover(ctx)
		if err == nil {
			for i, action := range waiting {
				ended, err := action.Ended(ctx, scan, idx, targets[i].local.ID)
				if err != nil {
					results[i].Error = pool.Errorf("failed", "%s, but could not see whether it ended: %v", results[i].How, err)
					delete(waiting, i)
				} else if ended {
					results[i].Stopped = true
					results[i].FinishWorktree(ctx, env, action, o.removeWorktree, o.force)
					delete(waiting, i)
				}
			}
			if len(waiting) == 0 || time.Now().After(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-time.After(250 * time.Millisecond):
				continue
			}
		}
		// The wait is cut short: what was done to each session is still told.
		for i := range waiting {
			results[i].Error = pool.Errorf("failed", "%s, but could not see whether it ended: %v", results[i].How, err)
		}
		break
	}
	remote.Wait()
	return results, nil
}

// stopOne applies the guards and stops one session on this machine, returning what it did.
func stopOne(ctx context.Context, env *agents.Env, s agents.Session, isSelf bool, o stopOptions) (agents.StopAction, error) {
	if isSelf && !o.force && !o.removeWorktree {
		// An agent started for another may end itself once its work is done: its pane was opened for it,
		// and closing it takes nothing of anyone else's. It is at work while it asks, so that is no bar.
		by, err := env.StartedFor(ctx, s)
		if err != nil {
			return agents.StopAction{}, err
		}
		if by != "" {
			return agents.Stop(ctx, env, s, agents.StopOptions{})
		}
	}
	if !o.force {
		switch {
		case isSelf:
			return agents.StopAction{}, fmt.Errorf("this may be your own session; pass --force to stop it")
		case s.Status == agents.StatusWorking || s.Status == agents.StatusBlocked:
			return agents.StopAction{}, fmt.Errorf("is %s; pass --force to stop it anyway", s.Status)
		}
	}
	return agents.Stop(ctx, env, s, agents.StopOptions{RemoveWorktree: o.removeWorktree, Force: o.force})
}

// selfID is the session running this command, or "" when a person runs it.
func selfID(ctx context.Context, env *agents.Env, idx agents.Index) string {
	me, err := agents.Self(ctx, env, idx, selfPID())
	if err != nil {
		return ""
	}
	return me.ID
}

// stopRemote stops agents on other machines through the org: one by its org ID, or the top-level agents
// of one machine. Each machine applies the guards of a stop there (a working or blocked agent needs
// Force, a subagent is refused) and takes the stop only from whoever it lets start agents on it. A server
// or machine whose cdrop is from before this says so, in the error or in that agent's result.
func stopRemote(ctx context.Context, m pool.Membership, req pool.StopRequest) ([]pool.StopResult, error) {
	if req.Timeout != nil && (*req.Timeout < 0 || *req.Timeout > pool.MaxStopTimeout) {
		return nil, fmt.Errorf("--timeout for an agent on another machine is from 0 to at most %s", pool.MaxStopTimeout)
	}
	out, err := (pool.Client{Membership: m}).Stop(ctx, req)
	if errors.Is(err, pool.ErrUnsupported) {
		if req.RemoveWorktree {
			return nil, fmt.Errorf("the org server cannot stop agents with worktree cleanup: update the server")
		}
		return nil, fmt.Errorf("the org's server runs a cdrop that cannot stop agents on other machines: update the server")
	}
	if err != nil {
		return nil, err
	}
	for i, r := range out.Results {
		if r.Error != nil && r.Error.Code == "unsupported" {
			machine, _, _ := pool.SplitID(r.ID)
			if req.RemoveWorktree {
				out.Results[i].Error = pool.Errorf("unsupported", "%s cannot stop agents with worktree cleanup: update cdrop on %s", machine, machine)
				continue
			}
			out.Results[i].Error = pool.Errorf("unsupported", "%s runs a cdrop that cannot stop agents for another machine: update cdrop on %s", machine, machine)
		}
	}
	return out.Results, nil
}
