package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/localhome"
	"contextdrop.dev/context-drop/internal/pool"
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
	// also are sessions that went with the ones named, because they carried them on.
	also []string
	// folders are the folders this machine shares, as absolute paths: the ones shared by hand, and
	// serviceDirs, the ones its installed daemon was started with (`--share DIR`, from a setup before
	// folders were kept in the file). A command that changes the folders saves them all in the file and
	// takes them out of the service (moved), so that from then on a change needs no restart.
	folders, serviceDirs  []string
	foldersChanged, moved bool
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
	byHand, err := pool.LoadFolders(n.home)
	if err != nil {
		return n, err
	}
	for _, f := range byHand {
		n.folders = append(n.folders, f.Path)
	}
	flags, _ := installedShare()
	for _, d := range flags.dirs {
		dir := absFolder(d)
		n.serviceDirs = append(n.serviceDirs, dir)
		if !slices.Contains(n.folders, dir) {
			n.folders = append(n.folders, dir)
		}
	}
	n.shared = pool.Shared{All: flags.all, Machine: n.member.Machine, Added: n.ids, Folders: n.folderPaths}
	return n, nil
}

// folderPaths are the shared folders as an agent's directory is compared with them: each path, and
// where its symlinks lead.
func (n *network) folderPaths() []string {
	var out []string
	for _, dir := range n.folders {
		out = append(out, pool.FolderPaths(dir)...)
	}
	return out
}

// folderOf is the shared folder a directory is in, or "".
func (n *network) folderOf(cwd string) string {
	for _, dir := range n.folders {
		if slices.ContainsFunc(pool.FolderPaths(dir), func(p string) bool { return pool.InFolder(cwd, p) }) {
			return dir
		}
	}
	return ""
}

// agentsIn counts the sessions working in a folder or below it.
func agentsIn(dir string, sessions []agents.Session) int {
	paths, count := pool.FolderPaths(dir), 0
	for _, s := range sessions {
		if slices.ContainsFunc(paths, func(p string) bool { return pool.InFolder(s.Cwd, p) }) {
			count++
		}
	}
	return count
}

// agentsHere says how many agents work in a folder now, like "3 agents here now", or "".
func agentsHere(dir string, sessions []agents.Session) string {
	switch count := agentsIn(dir, sessions); count {
	case 0:
		return ""
	case 1:
		return "1 agent here now"
	default:
		return fmt.Sprintf("%d agents here now", count)
	}
}

// setFolders makes these the shared folders, and reports whether that changed anything.
func (n *network) setFolders(dirs []string) bool {
	if slices.Equal(dirs, n.folders) {
		return false
	}
	n.folders, n.foldersChanged = dirs, true
	return true
}

func (n *network) shareFolder(dir string) bool {
	if slices.Contains(n.folders, dir) {
		return false
	}
	return n.setFolders(append(slices.Clone(n.folders), dir))
}

func (n *network) unshareFolder(dir string) bool {
	return n.setFolders(slices.DeleteFunc(slices.Clone(n.folders), func(have string) bool {
		return slices.Contains(pool.FolderPaths(have), dir) || have == dir
	}))
}

// isFolderTarget reports whether a target names a folder and not an agent: it is written as a path.
func isFolderTarget(target string) bool {
	if target == "." || target == ".." || target == "~" {
		return true
	}
	for _, prefix := range []string{"/", "~/", "./", "../"} {
		if strings.HasPrefix(target, prefix) {
			return true
		}
	}
	return false
}

// absFolder is a folder's absolute path with ~ expanded, whether or not the folder is still there.
func absFolder(d string) string {
	if d == "~" || strings.HasPrefix(d, "~/") {
		if home, err := userHome(); err == nil {
			d = filepath.Join(home, strings.TrimPrefix(d, "~"))
		}
	}
	if abs, err := filepath.Abs(d); err == nil {
		return abs
	}
	return filepath.Clean(d)
}

// folderToShare is the absolute path of a folder that is there.
func folderToShare(d string) (string, error) {
	abs := absFolder(d)
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return "", fmt.Errorf("there is no folder at %s", d)
	}
	return abs, nil
}

// leaveService takes the folders out of the installed daemon's flags, once they are saved in the file:
// the service is written again without them and restarted. From then on folders change without one.
func leaveService() (bool, error) {
	args, ok, err := serviceArgs()
	if err != nil || !ok {
		return false, err
	}
	var kept []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--share" && i+1 < len(args) {
			i++
			continue
		}
		kept = append(kept, args[i])
	}
	if len(kept) == len(args) {
		return false, nil
	}
	if _, err := installService(kept); err != nil {
		return false, err
	}
	return true, nil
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

// remove takes a session off, with the sessions the daemon added because they carry it on (its agent's
// next conversation after a /clear, its forks): a person who shared one session and takes it back means
// the work, whatever ID it has now. also lists those.
func (n *network) remove(id string) bool {
	also := pool.CarriedOn(n.added, id)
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
	return " Also took off " + also + ", which carried it on."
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
	}
}

func (n *network) save(idx agents.Index) error {
	live := func(id string) bool {
		return slices.ContainsFunc(idx.Sessions, func(s agents.Session) bool { return s.ID == id })
	}
	if len(n.unfollow) > 0 {
		n.change.Unfollow = func(p pool.SharedProcess) bool { return slices.Contains(n.unfollow, p.PID) }
	}
	if n.foldersChanged {
		n.change.Folders = &n.folders
	}
	if err := pool.SaveShared(n.home, live, time.Now(), n.change); err != nil {
		return err
	}
	if n.foldersChanged && len(n.serviceDirs) > 0 {
		moved, err := leaveService()
		if err != nil {
			return fmt.Errorf("the folders are saved, but the daemon still runs with its old ones (%w); `context-drop setup` restarts it", err)
		}
		n.moved, n.serviceDirs = moved, nil
	}
	return nil
}

// movedNote says the daemon was restarted, the one time folders move out of its flags.
const movedNote = "Restarted the daemon once to pick this up. From now on shared folders change without a restart."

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
		Use:   "share [TARGET | DIR]...",
		Short: "Add agents on this machine, or every agent in a folder, to the org's network",
		Long: "A machine in an org shares no agents until you add them. `share` puts agents on the org's network:\n" +
			"the org can then list and read them, and message them if this machine accepts messages (see\n" +
			"`context-drop setup`). Everything else on the machine stays invisible to the org.\n\n" +
			"TARGET is an ID, a unique prefix, or a session name, as `context-drop list --local` shows them, or `self`:\n" +
			"the agent running the command, which is how an agent adds itself when its person asks it to. With no\n" +
			"TARGET at a terminal, it opens a picker of this machine's shared folders and agents to check and\n" +
			"uncheck; anywhere else it prints what is on the network now.\n\n" +
			"DIR is a folder, written as a path (`~/code`, `./app`, `.`): every agent working in it or below it is\n" +
			"on the network, now and as agents start there, until `context-drop unshare DIR`.\n\n" +
			"A subagent follows the session it runs in. Sharing takes effect within a couple of seconds, and lasts\n" +
			"until `context-drop unshare`: an agent that starts a new conversation (Claude Code's /clear) stays\n" +
			"shared, and so does a fork of a shared Claude Code session. `context-drop start AGENT --share` starts\n" +
			"an agent already shared.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runShare(cmd, args, true, false, false, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print this machine's agents on the network as JSON")
	return cmd
}

func newUnshareCommand() *cobra.Command {
	var asJSON, all, allAgents, allFolders bool
	cmd := &cobra.Command{
		Use:   "unshare (TARGET | DIR)... | --all-agents | --all-folders",
		Short: "Take agents on this machine, or a shared folder, off the org's network",
		Long: "Take back `context-drop share`: the org can no longer list, read, or message the agent, as if it were\n" +
			"not there, and it stays off until it is shared again. The sessions that carry it on go with it: the one\n" +
			"its agent moved to after a /clear, and its forks. TARGET is as for share, `self` included. An agent in\n" +
			"a folder this machine shares stays shared until the folder is taken off: `context-drop unshare DIR`,\n" +
			"with the folder written as a path. On a machine that shares every agent, `context-drop setup` changes\n" +
			"that.\n\n" +
			"--all-agents takes off every agent added by hand and leaves shared folders as they are; --all-folders\n" +
			"takes off every shared folder and leaves the added agents. Give both to share nothing by hand.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if all {
				return fmt.Errorf("--all is gone, since folders can be shared here too: use --all-agents for every added agent, --all-folders for every shared folder, or both")
			}
			if (allAgents || allFolders) == (len(args) > 0) {
				return fmt.Errorf("name the agents or folders to take off the network, or pass --all-agents for every added agent, --all-folders for every shared folder")
			}
			return runShare(cmd, args, false, allAgents, allFolders, asJSON)
		},
	}
	cmd.Flags().BoolVar(&allAgents, "all-agents", false, "take every added agent off the network")
	cmd.Flags().BoolVar(&allFolders, "all-folders", false, "take every shared folder off the network")
	// --all meant the agents before folders could be shared here. It is refused with what to use in its
	// place, where an unknown flag would only say that it is unknown.
	cmd.Flags().BoolVar(&all, "all", false, "replaced by --all-agents and --all-folders")
	_ = cmd.Flags().MarkHidden("all")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print this machine's agents on the network as JSON")
	return cmd
}

func runShare(cmd *cobra.Command, targets []string, add, allAgents, allFolders, asJSON bool) error {
	n, err := readNetwork()
	if err != nil {
		return err
	}
	env, _, idx, err := discover(cmd.Context())
	if err != nil {
		return err
	}
	org, out, all := n.member.Org, cmd.OutOrStdout(), allAgents || allFolders
	if asJSON {
		out = cmd.ErrOrStderr()
	}
	switch {
	case add && len(targets) == 0 && hasTerminal(cmd) && !asJSON:
		return runSharePicker(cmd, n, env, idx)
	case add && len(targets) == 0:
		// Nobody to ask: say what is on the network.
	case all:
		if allAgents {
			n.change.RemoveAll = true
			for _, a := range slices.Clone(n.added) {
				n.remove(a.ID)
				fmt.Fprintf(out, "Took %s off %s's network.\n", a.ID, org)
			}
		}
		if allFolders {
			if len(n.folders) == 0 {
				fmt.Fprintln(out, "This machine shares no folders.")
			}
			for _, dir := range slices.Clone(n.folders) {
				n.unshareFolder(dir)
				fmt.Fprintf(out, "Took %s off %s's network.\n", shortPath(dir), org)
			}
		}
	default:
		for _, target := range targets {
			if isFolderTarget(target) {
				if err := shareFolderTarget(out, n, topLevel(idx.Sessions), target, add); err != nil {
					return err
				}
				continue
			}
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
				if dir := n.folderOf(s.Cwd); n.by(s) == pool.SharedFolder && dir != "" {
					fmt.Fprintf(out, "%s is still on %s's network: this machine shares %s. `context-drop unshare %s` takes the folder off.\n", where, org, shortPath(dir), shortPath(dir))
				} else {
					fmt.Fprintf(out, "%s is still on %s's network: this machine shares every agent. `context-drop setup` changes what it shares.\n", where, org)
				}
			default:
				fmt.Fprintf(out, "Took %s off %s's network.%s\n", where, org, n.alsoTook())
			}
		}
	}
	if len(targets) > 0 || all {
		if err := n.save(idx); err != nil {
			return err
		}
		if n.moved {
			fmt.Fprintln(out, movedNote)
		}
	}
	on := n.onNetwork(idx)
	if asJSON {
		return writeJSON(cmd.OutOrStdout(), struct {
			Org     string        `json:"org"`
			Machine string        `json:"machine"`
			Folders []string      `json:"folders"`
			Agents  []sharedAgent `json:"agents"`
		}{org, n.member.Machine, append([]string{}, n.folders...), on})
	}
	if len(targets) == 0 && !all {
		if len(on) == 0 {
			fmt.Fprintf(out, "None of this machine's agents are on %s's network. Add one with `context-drop share TARGET` (`context-drop list --local` shows them).\n", org)
		}
		for _, dir := range n.folders {
			fmt.Fprintf(out, "%s  folder\n", shortPath(dir))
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

// shareFolderTarget shares a folder, or takes one off, and says what that does.
func shareFolderTarget(out io.Writer, n *network, sessions []agents.Session, target string, add bool) error {
	org := n.member.Org
	if !add {
		dir := absFolder(target)
		switch {
		case n.unshareFolder(dir):
			fmt.Fprintf(out, "Took %s off %s's network. Agents there that were added by hand stay on it.\n", shortPath(dir), org)
		case n.shared.All:
			fmt.Fprintf(out, "%s is not a shared folder: this machine shares every agent. `context-drop setup` changes what it shares.\n", shortPath(dir))
		default:
			fmt.Fprintf(out, "%s is not a shared folder.\n", shortPath(dir))
		}
		return nil
	}
	dir, err := folderToShare(target)
	if err != nil {
		return err
	}
	if !n.shareFolder(dir) {
		fmt.Fprintf(out, "%s is already shared with %s.\n", shortPath(dir), org)
		return nil
	}
	here := "No agent is working there now"
	if said := agentsHere(dir, sessions); said != "" {
		here = strings.TrimSuffix(said, " here now") + " there now"
	}
	fmt.Fprintf(out, "Shared %s with %s: every agent working in it is on the network. %s.\n", shortPath(dir), org, here)
	return nil
}

// agentItems are a machine's live agents as a checklist: each with its harness's mark, name, folder,
// and status, checked when it is on the network. One the machine shares anyway shows why and stays.
func agentItems(n *network, sessions []agents.Session) []*checkItem {
	var items []*checkItem
	for _, s := range sessions {
		it := &checkItem{mark: harnessMarks[s.Agent], label: s.ID}
		// was is whether it was added by hand, which is what checking and unchecking it changes.
		it.was = slices.Contains(n.ids(), s.ID)
		setAgentItem(it, n, s, it.was)
		items = append(items, it)
	}
	return items
}

// setAgentItem draws an agent's line for what the machine shares now: checked as added says, or
// checked and fixed, with why, when every agent or its folder is shared.
func setAgentItem(it *checkItem, n *network, s agents.Session, added bool) {
	note := []string{}
	if name := label(s); name != "" {
		note = append(note, truncateRunes(name, 36))
	}
	note = append(note, shortPath(s.Cwd), s.Status)
	it.checked, it.locked = added, false
	switch n.by(s) {
	case pool.SharedAll:
		it.checked, it.locked = true, true
		note = append(note, "every agent is shared")
	case pool.SharedFolder:
		it.checked, it.locked = true, true
		note = append(note, "its folder is shared")
	}
	it.note = strings.Join(note, " · ")
}

// pickAgents makes the added agents match what was checked, and says what changed. It saves nothing.
func pickAgents(ctx context.Context, n *network, env *agents.Env, idx agents.Index, sessions []agents.Session, items []*checkItem) (added, removed []string) {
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
	return added, removed
}

// applyPicked makes the network match what was checked, and says what changed.
func applyPicked(ctx context.Context, n *network, env *agents.Env, idx agents.Index, sessions []agents.Session, items []*checkItem) (added, removed []string, err error) {
	added, removed = pickAgents(ctx, n, env, idx, sessions, items)
	if len(added)+len(removed) == 0 {
		return nil, nil, nil
	}
	return added, removed, n.save(idx)
}

// addFolderPage asks for a folder to share.
func addFolderPage() *inputPage {
	return &inputPage{title: "Add a Folder", placeholder: "~/work",
		validate: func(v string) string {
			if v == "" {
				return "Type a folder, or press esc to go back."
			}
			if _, err := expandDir(v); err != nil {
				return "There is no folder at " + v + "."
			}
			return ""
		}}
}

// runSharePicker is `context-drop share` at a terminal: the folders this machine shares and its agents,
// to check and uncheck. A folder's agents show as shared while it is checked.
func runSharePicker(cmd *cobra.Command, n *network, env *agents.Env, idx agents.Index) error {
	sessions := topLevel(idx.Sessions)
	if len(sessions) == 0 && len(n.folders) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No agents are running on this machine. Start one, then run `context-drop share` again; from inside an agent, `context-drop share self`. `context-drop share DIR` shares every agent that works in a folder.")
		return nil
	}
	t := newTUI(cmd, "Agents on the network")
	defer t.close()
	before := slices.Clone(n.folders)
	folderItem := func(dir string, was bool) *checkItem {
		return &checkItem{label: shortPath(dir), note: agentsHere(dir, sessions), checked: true, was: was}
	}
	var dirs []string // the folder of each folder line, in order
	var folderItems []*checkItem
	for _, dir := range before {
		dirs, folderItems = append(dirs, dir), append(folderItems, folderItem(dir, true))
	}
	addFolder := &checkItem{label: "Add a folder…", action: true}
	agentLines := agentItems(n, sessions)
	added := make([]bool, len(sessions)) // whether each agent is checked itself, kept while its folder fixes its line
	for i, it := range agentLines {
		added[i] = it.was
	}
	p := &checkPage{
		title:   "Which Agents Can " + n.member.Org + " Reach?",
		details: []string{"Checked agents are on the org's network: it can list and read them, and message them if this machine accepts messages. A checked folder puts every agent working in it there. The rest stay invisible to the org."},
		noun:    "Change", changes: true,
		confirm: "save", leaves: "cancel",
	}
	// layout puts the lines on the page, and redraws the agents for the folders checked now.
	layout := func() {
		var checked []string
		for i, it := range folderItems {
			it.heading = ""
			if it.checked {
				checked = append(checked, dirs[i])
			}
		}
		n.folders = checked
		for i, s := range sessions {
			if it := agentLines[i]; !it.locked {
				added[i] = it.checked
			}
			agentLines[i].heading = ""
			setAgentItem(agentLines[i], n, s, added[i])
		}
		addFolder.heading = ""
		p.items = append(append(slices.Clone(folderItems), addFolder), agentLines...)
		p.items[0].heading = "Folders"
		if len(agentLines) > 0 {
			agentLines[0].heading = "Agents"
		}
	}
	p.changed = layout
	layout()
	if len(agentLines) > 0 {
		// The agents are what the picker is mostly for: start on the first, under the folders.
		p.cursor = len(folderItems) + 1
	}
	for {
		if t.run(p) != navNext {
			t.note("Nothing was changed.")
			return nil
		}
		if p.picked < 0 {
			break
		}
		in := addFolderPage()
		switch t.run(in) {
		case navQuit:
			t.note("Nothing was changed.")
			return nil
		case navNext:
			dir, _ := expandDir(in.text())
			if i := slices.Index(dirs, dir); i >= 0 {
				folderItems[i].checked, p.cursor = true, i
			} else {
				dirs, folderItems = append(dirs, dir), append(folderItems, folderItem(dir, false))
				p.cursor = len(folderItems) - 1 // on the folder just added, where enter saves
			}
			layout()
		}
	}
	after := slices.Clone(n.folders)
	n.folders = before
	n.setFolders(after)
	picked, removed := pickAgents(cmd.Context(), n, env, idx, sessions, agentLines)
	if !n.foldersChanged && len(picked)+len(removed) == 0 {
		t.note("Nothing was changed.")
		return nil
	}
	if err := n.save(idx); err != nil {
		return err
	}
	var shared, took []string
	for _, dir := range after {
		if !slices.Contains(before, dir) {
			shared = append(shared, shortPath(dir))
		}
	}
	for _, dir := range before {
		if !slices.Contains(after, dir) {
			took = append(took, shortPath(dir))
		}
	}
	if all := append(shared, picked...); len(all) > 0 {
		t.step("shared", "Shared "+strings.Join(all, ", ")+" with "+n.member.Org)
	}
	if all := append(took, removed...); len(all) > 0 {
		t.step("unshared", "Took "+strings.Join(all, ", ")+" off "+n.member.Org+"'s network")
	}
	if n.moved {
		t.note(movedNote)
	}
	t.close()
	warnDaemon(cmd, len(shared)+len(picked) > 0)
	return nil
}
