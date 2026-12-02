package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/localhome"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/update"
	"github.com/spf13/cobra"
)

// Connecting a machine to an org shares none of its agents. An agent is on the org's network once
// someone on the machine adds it (`context-drop share`), and the list of added agents lives on the
// machine, where its daemon enforces it: the server never hears of the others.

// network is what this machine shares, read the way its daemon does: the installed service's flags and
// the added agents.
type network struct {
	member pool.Membership
	home   string
	shared pool.Shared
	// added is the added list as this command read it, with its own changes made to it: what the
	// command shows. What it writes is change, applied to the file as it is then (pool.SaveShared).
	added  []pool.AddedAgent
	change pool.SharedChange
	// unfollow are the PIDs of the agent processes this command stops following.
	unfollow []int
	// stop are those processes, with when each started, to stop following for as long as they run:
	// the command that started the agent, if one did, does not follow itself again.
	stop []pool.SharedProcess
	// also are sessions that went with the ones named, because they carried them on.
	also []string
}

func readNetwork() (*network, error) {
	n := &network{}
	var err error
	if n.member, err = membership(); err != nil {
		return n, err
	}
	if n.home, err = localhome.Ensure(); err != nil {
		return n, err
	}
	if n.added, err = pool.LoadAdded(n.home); err != nil {
		return n, err
	}
	flags, _ := installedShare()
	dirs, _ := shareDirs(flags.dirs)
	n.shared = pool.Shared{All: flags.all, Dirs: dirs, Machine: n.member.Machine, Added: n.ids}
	return n, nil
}

func (n *network) ids() []string {
	ids := make([]string, len(n.added))
	for i, a := range n.added {
		ids[i] = a.ID
	}
	return ids
}

// by says why the org can reach a session: pool.SharedAdded, SharedFolder, SharedAll, or "".
func (n *network) by(s agents.Session) string {
	return n.shared.SharedBy(pool.FromSession(n.member.Machine, s))
}

func (n *network) add(id string) bool {
	if slices.Contains(n.ids(), id) {
		return false
	}
	a := pool.AddedAgent{ID: id, Added: time.Now().UTC()}
	n.added = append(n.added, a)
	n.change.Add = append(n.change.Add, a)
	return true
}

// remove takes a session off with the rest of its conversation: the sessions its agent held before and
// after each /clear. A person who shared a chat and takes it back means the chat, whichever of its IDs
// they name. Its forks are chats of their own and stay. also lists the others taken off.
func (n *network) remove(id string) bool {
	also := pool.SameChat(n.added, id)
	before := len(n.added)
	n.added = slices.DeleteFunc(n.added, func(a pool.AddedAgent) bool { return a.ID == id || slices.Contains(also, a.ID) })
	if len(n.added) == before {
		return false
	}
	n.change.Remove = append(n.change.Remove, id)
	n.also = append(n.also, also...)
	return true
}

// alsoTook says which sessions went with the last ones taken off, for the line that reports it.
func (n *network) alsoTook() string {
	if len(n.also) == 0 {
		return ""
	}
	also := strings.Join(n.also, ", ")
	n.also = nil
	return " Also took off " + also + ", the same conversation under another ID."
}

// following notes the process a just-shared session runs in, when it is one to follow (agents.Holder).
func (n *network) following(ctx context.Context, env *agents.Env, idx agents.Index, s agents.Session) {
	if env == nil {
		return
	}
	if proc, ok := agents.Holder(ctx, env, idx, s); ok {
		n.change.Follow = append(n.change.Follow, pool.SharedProcess{PID: proc.PID, Started: proc.Start, Added: time.Now().UTC(), Session: s.ID})
	}
}

// unfollowing stops following the process a session taken off the network runs in, and any that
// started it, so the next scan does not put the session straight back.
func (n *network) unfollowing(ctx context.Context, env *agents.Env, s agents.Session) {
	if env == nil {
		return
	}
	table, err := env.Procs(ctx)
	if err != nil {
		return
	}
	for pid, seen := s.PID, 0; pid > 1 && seen < 64; pid, seen = table[pid].PPID, seen+1 {
		n.unfollow = append(n.unfollow, pid)
		// Only the agent and a command that started it would follow themselves again; the shell and
		// terminal above them never do.
		if p, ok := table[pid]; ok && !p.Start.IsZero() && (pid == s.PID || isLauncher(p.Command)) {
			n.stop = append(n.stop, pool.SharedProcess{PID: pid, Started: p.Start, Added: time.Now().UTC(), Session: s.ID})
		}
	}
}

func (n *network) save(idx agents.Index) error {
	live := func(id string) bool {
		return slices.ContainsFunc(idx.Sessions, func(s agents.Session) bool { return s.ID == id })
	}
	if len(n.unfollow) > 0 {
		n.change.Unfollow = func(p pool.SharedProcess) bool { return slices.Contains(n.unfollow, p.PID) }
		n.change.Stop = n.stop
	}
	return pool.SaveShared(n.home, live, time.Now(), n.change)
}

// sharedAgent is one of this machine's agents on the org's network, as `share --json` prints it.
type sharedAgent struct {
	// ID is the agent's ID in the org, like laptop/cc-49901f7f; Session its ID on this machine.
	ID      string `json:"id"`
	Session string `json:"session"`
	Agent   string `json:"agent"`
	Cwd     string `json:"cwd,omitempty"`
	Name    string `json:"name,omitempty"`
	// By is why it is shared: "added", "folder" (the machine shares its folder), or "all".
	By string `json:"by"`
}

// onNetwork lists this machine's live top-level agents the org can reach.
func (n *network) onNetwork(idx agents.Index) []sharedAgent {
	out := []sharedAgent{}
	for _, s := range topLevel(idx.Sessions) {
		if by := n.by(s); by != "" {
			out = append(out, sharedAgent{ID: n.member.Machine + "/" + s.ID, Session: s.ID, Agent: s.Agent, Cwd: s.Cwd, Name: label(s), By: by})
		}
	}
	return out
}

// shareTarget finds the session a target names: "self" (the agent running the command), an org ID on
// this machine, or anything `list` accepts. A subagent stands for the session it runs in, which it
// follows on and off the network.
func shareTarget(cmd *cobra.Command, env *agents.Env, idx agents.Index, machine, target string) (agents.Session, error) {
	if target == "self" {
		s, err := agents.Self(cmd.Context(), env, idx, selfPID())
		if errors.Is(err, agents.ErrNoSelf) {
			return s, fmt.Errorf("`self` is the agent running this command, and this is not running inside one; name an agent from `context-drop list --local`")
		}
		return s, err
	}
	if m, session, ok := pool.SplitID(target); ok {
		if m != machine {
			return agents.Session{}, fmt.Errorf("%s is on %s; an agent is shared from its own machine, so run this there", target, m)
		}
		target = session
	}
	s, err := idx.Resolve(target)
	if err != nil {
		return s, err
	}
	if s.Subagent {
		if parent, ok := idx.Parent(s); ok {
			return parent, nil
		}
	}
	return s, nil
}

func newShareCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "share [TARGET...]",
		Short: "Add agents on this machine to the org's network",
		Long: "A machine in an org shares no agents until you add them. `share` puts agents on the org's network:\n" +
			"the org can then list and read them, and message them if this machine accepts messages (see\n" +
			"`context-drop setup`). Everything else on the machine stays invisible to the org.\n\n" +
			"TARGET is an ID, a unique prefix, or a session name, as `context-drop list --local` shows them, or `self`:\n" +
			"the agent running the command, which is how an agent adds itself when its person asks it to. With no\n" +
			"TARGET at a terminal, it opens a picker of this machine's agents to check and uncheck; anywhere else it\n" +
			"prints the agents on the network now.\n\n" +
			"A subagent follows the session it runs in. Sharing takes effect within a couple of seconds, and lasts\n" +
			"until `context-drop unshare`: an agent that starts a new conversation (Claude Code's /clear) stays\n" +
			"shared, and so does a fork of a shared Claude Code session. `context-drop start AGENT --share` starts\n" +
			"an agent already shared.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runShare(cmd, args, true, false, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print this machine's agents on the network as JSON")
	return cmd
}

func newUnshareCommand() *cobra.Command {
	var asJSON, all bool
	cmd := &cobra.Command{
		Use:   "unshare (TARGET... | --all)",
		Short: "Take agents on this machine off the org's network",
		Long: "Take back `context-drop share`: the org can no longer list, read, or message the agent, as if it were\n" +
			"not there, and it stays off until it is shared again. The whole conversation goes, whichever of its IDs\n" +
			"you name: the sessions before and after each /clear. Its forks are their own and stay. TARGET is as\n" +
			"for share, `self` included. An agent in\n" +
			"a folder this machine shares, or on a machine that shares every agent, stays shared; `context-drop\n" +
			"setup` changes that.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if all == (len(args) > 0) {
				return fmt.Errorf("name the agents to take off the network, or pass --all for every added one")
			}
			return runShare(cmd, args, false, all, asJSON)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "take every added agent off the network")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print this machine's agents on the network as JSON")
	return cmd
}

func runShare(cmd *cobra.Command, targets []string, add, all, asJSON bool) error {
	n, err := readNetwork()
	if err != nil {
		return err
	}
	env, _, idx, err := discover(cmd.Context())
	if err != nil {
		return err
	}
	org, out := n.member.Org, cmd.OutOrStdout()
	if asJSON {
		out = cmd.ErrOrStderr()
	}
	switch {
	case add && len(targets) == 0 && hasTerminal(cmd) && !asJSON:
		return runSharePicker(cmd, n, env, idx)
	case add && len(targets) == 0:
		// Nobody to ask: say what is on the network.
	case all:
		n.change.RemoveAll = true
		for _, a := range slices.Clone(n.added) {
			n.remove(a.ID)
			fmt.Fprintf(out, "Took %s off %s's network.\n", a.ID, org)
		}
	default:
		for _, target := range targets {
			s, err := shareTarget(cmd, env, idx, n.member.Machine, target)
			if err != nil {
				// An added session that has ended can still be taken off by its ID.
				if !add && n.remove(target) {
					fmt.Fprintf(out, "Took %s off %s's network.%s\n", target, org, n.alsoTook())
					continue
				}
				return err
			}
			where := fmt.Sprintf("%s (%s, %s)", s.ID, s.Agent, shortPath(s.Cwd))
			if add {
				n.following(cmd.Context(), env, idx, s)
			} else {
				n.unfollowing(cmd.Context(), env, s)
				// Named to be taken off, it stays off, even if nothing had added it yet.
				n.change.Remove = append(n.change.Remove, s.ID)
			}
			switch {
			case add && !n.add(s.ID):
				fmt.Fprintf(out, "%s is already on %s's network.\n", where, org)
			case add:
				fmt.Fprintf(out, "Shared %s with %s as %s/%s.\n", where, org, n.member.Machine, s.ID)
			case !n.remove(s.ID) && n.by(s) == "":
				fmt.Fprintf(out, "%s is not on %s's network.\n", where, org)
			case n.by(s) != "":
				why := "this machine shares every agent"
				if n.by(s) == pool.SharedFolder {
					why = "this machine shares its folder"
				}
				fmt.Fprintf(out, "%s is still on %s's network: %s. `context-drop setup` changes what it shares.\n", where, org, why)
			default:
				fmt.Fprintf(out, "Took %s off %s's network.%s\n", where, org, n.alsoTook())
			}
		}
	}
	if len(targets) > 0 || all {
		if err := n.save(idx); err != nil {
			return err
		}
	}
	on := n.onNetwork(idx)
	if asJSON {
		return writeJSON(cmd.OutOrStdout(), struct {
			Org     string        `json:"org"`
			Machine string        `json:"machine"`
			Agents  []sharedAgent `json:"agents"`
		}{org, n.member.Machine, on})
	}
	if len(targets) == 0 && !all {
		if len(on) == 0 {
			fmt.Fprintf(out, "None of this machine's agents are on %s's network. Add one with `context-drop share TARGET` (`context-drop list --local` shows them).\n", org)
		}
		for _, a := range on {
			fmt.Fprintf(out, "%s  %s  %s  %s\n", a.ID, a.Agent, shortPath(a.Cwd), a.By)
		}
	}
	warnDaemon(cmd, add && len(targets) > 0)
	return nil
}

// warnDaemon says so when nothing on this machine is connected to the org, after an agent was shared
// that the org then cannot reach.
func warnDaemon(cmd *cobra.Command, shared bool) {
	if !shared {
		return
	}
	st, ok, err := readService()
	switch {
	case err != nil:
	case !ok:
		fmt.Fprintln(cmd.ErrOrStderr(), "The daemon is not installed here, so the org cannot reach this machine until `context-drop daemon` runs; `context-drop setup` installs it.")
	case !st.Running:
		fmt.Fprintln(cmd.ErrOrStderr(), "The daemon is installed but not running, so the org cannot reach this machine; see `context-drop daemon status`.")
	}
}

// agentItems are a machine's live agents as a checklist: each with its harness's mark, name, folder,
// and status, checked when it is on the network. One the machine shares anyway shows why and stays.
func agentItems(n *network, sessions []agents.Session) []*checkItem {
	var items []*checkItem
	for _, s := range sessions {
		it := &checkItem{mark: harnessMarks[s.Agent], label: s.ID, checked: n.by(s) != ""}
		it.was = it.checked
		note := []string{}
		if name := label(s); name != "" {
			note = append(note, truncateRunes(name, 36))
		}
		note = append(note, shortPath(s.Cwd), s.Status)
		switch n.by(s) {
		case pool.SharedAll:
			it.locked = true
			note = append(note, "every agent is shared")
		case pool.SharedFolder:
			it.locked = true
			note = append(note, "its folder is shared")
		}
		it.note = strings.Join(note, " · ")
		items = append(items, it)
	}
	return items
}

// applyPicked makes the network match what was checked, and says what changed.
func applyPicked(ctx context.Context, n *network, env *agents.Env, idx agents.Index, sessions []agents.Session, items []*checkItem) (added, removed []string, err error) {
	for i, s := range sessions {
		switch {
		case items[i].locked:
		case items[i].checked && n.add(s.ID):
			n.following(ctx, env, idx, s)
			added = append(added, s.ID)
		case !items[i].checked && n.remove(s.ID):
			n.unfollowing(ctx, env, s)
			removed = append(removed, s.ID)
		}
	}
	if len(added)+len(removed) == 0 {
		return nil, nil, nil
	}
	return added, removed, n.save(idx)
}

// runSharePicker is `context-drop share` at a terminal: this machine's agents, to check and uncheck.
func runSharePicker(cmd *cobra.Command, n *network, env *agents.Env, idx agents.Index) error {
	sessions := topLevel(idx.Sessions)
	if len(sessions) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No agents are running on this machine. Start one, then run `context-drop share` again; from inside an agent, `context-drop share self`.")
		return nil
	}
	t := newTUI(cmd, "Agents on the network")
	defer t.close()
	p := &checkPage{
		title:   "Which Agents Can " + n.member.Org + " Reach?",
		details: []string{"Checked agents are on the org's network: it can list and read them, and message them if this machine accepts messages. The rest stay invisible to it."},
		items:   agentItems(n, sessions),
		noun:    "Change", changes: true,
		confirm: "save", leaves: "cancel",
	}
	if t.run(p) != navNext {
		t.note("Nothing was changed.")
		return nil
	}
	added, removed, err := applyPicked(cmd.Context(), n, env, idx, sessions, p.items)
	if err != nil {
		return err
	}
	if len(added) > 0 {
		t.step("shared", "Shared "+strings.Join(added, ", ")+" with "+n.member.Org)
	}
	if len(removed) > 0 {
		t.step("unshared", "Took "+strings.Join(removed, ", ")+" off "+n.member.Org+"'s network")
	}
	if len(added)+len(removed) == 0 {
		t.note("Nothing was changed.")
	}
	t.close()
	warnDaemon(cmd, len(added) > 0)
	return nil
}

// isLauncher reports whether command is `context-drop <harness>` or `cdrop <harness>`: a command that
// starts an agent and follows itself so the agent is shared.
func isLauncher(command string) bool {
	fields := strings.Fields(command)
	if len(fields) < 2 {
		return false
	}
	name := filepath.Base(fields[0])
	return (name == "context-drop" || name == update.ShortName) && slices.Contains(agents.Kinds, fields[1])
}
