package pool

import (
	"context"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// StartWait is how long the server waits for a machine to start an agent with the default launch
// timeout: the agent gets a minute to appear, and the first message some more to be delivered.
const StartWait = 3 * time.Minute

// MaxStartTimeout is the longest a caller may give an agent to appear on another machine
// (StartOptions.Timeout). It keeps the server's wait for the start (StartWaitFor) inside the 16 minutes
// a Client lets a call run.
const MaxStartTimeout = 10 * time.Minute

// StartWaitFor is how long the server waits for a machine to start an agent that gets timeout to appear:
// that, and two minutes more for the first message, as StartWait gives the default minute.
func StartWaitFor(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return StartWait
	}
	return max(StartWait, min(timeout, MaxStartTimeout)+2*time.Minute)
}

// The calls that start an agent on a daemon. CallStartWith is CallStart with StartOptions: a daemon from
// before them answers it unsupported, so it never starts an agent its own way when the caller asked for
// another.
const (
	// A previous daemon must not start the agent in the source checkout.
	CallStartWorktree       = "start_worktree"
	CallStartWorktreeScoped = "start_worktree_scoped"
	CallStart               = "start"
	CallStartWith           = "start_with"
	// CallStartLaunch is CallStartWith for a start that names a launcher (StartOptions.Launcher), or that
	// a hire asks for with arguments: a daemon from before it answers unsupported, so it never
	// starts the agent without the launcher it was asked for (on a hosted model where a local one was
	// asked for), or with arguments it does not hold to its owner's say.
	CallStartLaunch = "start_launch"
)

// StartCall selects the oldest wire method that cannot silently drop a requested option.
func StartCall(asker string, o StartOptions) string {
	switch {
	case o.Worktree != nil:
		return CallStartWorktree
	case o.Launcher != "" || len(o.LauncherArgs) > 0 || IsAgentMachine(asker) && len(o.Args) > 0:
		return CallStartLaunch
	case len(o.Names()) > 0:
		return CallStartWith
	}
	return CallStart
}

// CallStartsIn asks a machine where a hire starts agents on it. A daemon from before it
// answers unsupported.
const CallStartsIn = "starts_in"

// LocalStartsIn asks where the hire Origin names starts agents on this machine.
type LocalStartsIn struct {
	Origin    *Origin              `json:"origin,omitempty"`
	HireScope *AuthorizedHireStart `json:"hire_scope,omitempty"`
	Details   bool                 `json:"details,omitempty"` // inspect the granted folders on disk
}

// StartPlace is where a hire starts agents on a machine that lets it: the folders its owner
// named for it (Named), or with none named the ones the machine shares. None is a machine that lets it in
// but where it starts nothing.
type StartPlace struct {
	Folders       []string     `json:"folders"`
	Named         bool         `json:"named,omitempty"`
	FolderDetails []FolderInfo `json:"folder_details,omitempty"`
}

// FolderInfo is a live check of one start folder. Repo names its origin as owner/repo, when known.
type FolderInfo struct {
	Path     string `json:"path"`
	Exists   bool   `json:"exists"`
	Repo     string `json:"repo"`
	NoOrigin bool   `json:"no_origin,omitempty"` // confirmed absent; an empty Repo alone is inconclusive
}

// StartPlacer is a Local that says where a hire starts agents on it.
type StartPlacer interface {
	StartsIn(ctx context.Context, in LocalStartsIn) (StartPlace, error)
}

// StartOptions are how the caller wants an agent started on another machine, as `cdrop start` takes them
// on its own. Each one left empty is that machine's choice: its launch_in, its launch_command, a new
// window, no arguments, and a minute to appear.
type StartOptions struct {
	Worktree *agents.WorktreeSpec `json:"worktree,omitempty"`
	// In is the multiplexer: tmux, herdr, or rex. The apps need a person there to start an agent.
	In string `json:"in,omitempty"`
	// Command is the command line that starts the agent instead of its bare executable; "{agent}"
	// becomes the agent's name, so "dari {agent}" runs `dari claude`.
	Command string `json:"command,omitempty"`
	// Session, Window, and Pane name where in the multiplexer to open it (agents.Placement). With none
	// named the machine picks the session (agents.DefaultPlace).
	Session string `json:"session,omitempty"`
	Window  string `json:"window,omitempty"`
	Pane    string `json:"pane,omitempty"`
	// Launcher is a launcher the agent starts through, one of agents.Launchers, and LauncherArgs the
	// words that go to it straight after the agent's kind: Launcher "dari" with LauncherArgs ["--local"]
	// runs `dari pi --local`. Each word is one argument as written; nothing in them is expanded or split.
	Launcher     string   `json:"launcher,omitempty"`
	LauncherArgs []string `json:"launcher_args,omitempty"`
	// Args go to the agent after its command, each one argument as written.
	Args []string `json:"args,omitempty"`
	// Timeout bounds the wait for the agent to appear, up to MaxStartTimeout; nil is the machine's own.
	// Zero, as a local `start --timeout 0`, does not wait.
	Timeout *time.Duration `json:"timeout,omitempty"`
}

// Names are the options set, by the words StartResult.Applied uses.
func (o StartOptions) Names() []string {
	var names []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"worktree", o.Worktree != nil}, {"in", o.In != ""}, {"command", o.Command != ""}, {"launcher", o.Launcher != ""}, {"launcher_args", len(o.LauncherArgs) > 0},
		{"session", o.Session != ""}, {"window", o.Window != ""},
		{"pane", o.Pane != ""}, {"args", len(o.Args) > 0}, {"timeout", o.Timeout != nil},
	} {
		if f.set {
			names = append(names, f.name)
		}
	}
	return names
}

// AppearWithin is the timeout asked for, zero when none is.
func (o StartOptions) AppearWithin() time.Duration {
	if o.Timeout == nil {
		return 0
	}
	return *o.Timeout
}

// At is where in the multiplexer the options open the agent.
func (o StartOptions) At() agents.Placement {
	return agents.Placement{Session: o.Session, Window: o.Window, Pane: o.Pane}
}

// StartRequest is the input of `start`: an agent to start on another machine.
type StartRequest struct {
	// Machine is the machine to start it on.
	Machine string `json:"machine"`
	// Kind is claude, codex, pi, opencode, or agy.
	Kind string `json:"kind"`
	// Dir is an absolute directory on that machine; empty is its owner's home directory.
	Dir    string `json:"dir,omitempty"`
	Name   string `json:"name,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	// Trust accepts a folder-trust prompt, which nobody on that machine is there to answer.
	Trust bool   `json:"trust,omitempty"`
	From  string `json:"from,omitempty"`
	// Agent is the starting agent's session on the calling machine, if an agent starts it.
	Agent string `json:"agent,omitempty"`
	StartOptions
}

// StartResult is what a remote start returns.
type StartResult struct {
	agents.WorktreeResult
	// ID is the new agent's org ID, like laptop/cc-1234abcd; empty when it did not appear in time.
	ID     string `json:"id,omitempty"`
	Status string `json:"status"`
	Screen string `json:"screen,omitempty"`
	Mux    string `json:"mux,omitempty"`
	Pane   string `json:"pane,omitempty"`
	// Session is the multiplexer session the pane opened in (herdr: its workspace), by its name: the one
	// asked for, or the one the machine picked. A machine from before it leaves it out.
	Session string `json:"session,omitempty"`
	// Sent says whether the prompt was delivered.
	Sent bool `json:"sent,omitempty"`
	// Applied names the StartOptions the agent was started with (StartOptions.Names). A machine or
	// server from before them leaves out what it did not pass on or use, which the caller checks.
	Applied []string `json:"applied,omitempty"`
	// Prior is how many messages in the agent's transcript already held Prompt when it was sent (a
	// resumed session may have been asked the same words), so a wait for the reply counts only a match
	// beyond them (ReplyAfter). A machine from before it leaves it zero: its session is brand new.
	Prior int `json:"prior,omitempty"`
	// PriorUnknown is set when the prompt went on the agent's command line and the session it started
	// holds something from before the launch (its arguments resumed one) or could not be read, so an
	// earlier copy of the prompt cannot be told from this one: there is no reply to wait for.
	PriorUnknown bool `json:"prior_unknown,omitempty"`
}

// LocalStart is the input of a "start" or "start_with" call to a daemon.
type LocalStart struct {
	Kind    string `json:"kind"`
	Dir     string `json:"dir,omitempty"`
	Name    string `json:"name,omitempty"`
	Prompt  string `json:"prompt,omitempty"`
	Trust   bool   `json:"trust,omitempty"`
	From    string `json:"from,omitempty"`
	ReplyTo string `json:"reply_to,omitempty"`
	// Origin is who asked for it, which the daemon accepts or refuses as it does a message.
	Origin *Origin `json:"origin,omitempty"`
	// Unattended starts the agent so that it asks nobody for permission: nobody is at its terminal. The
	// machine sets it itself, for an agent a hire starts; what a caller sends is not read.
	Unattended   bool                 `json:"-"`
	AllowedRepos []string             `json:"allowed_repos,omitempty"`
	HireScope    *AuthorizedHireStart `json:"hire_scope,omitempty"`
	allowRepo    func(string) error
	StartOptions
}

// unattendedFlags start a harness so that it runs its tools without asking: the first is the flag given,
// unless the command line already has one of them. A harness not here has no such prompt, or no flag for it.
var unattendedFlags = map[string][]string{
	"claude": {"--dangerously-skip-permissions", "--permission-mode"},
	"codex":  {"--dangerously-bypass-approvals-and-sandbox", "--yolo"},
}

// unattended adds to args the flag that starts kind without permission prompts, where the command line
// (its command, or its launcher's arguments, which go on to the agent) does not already choose how it asks.
func unattended(kind, command string, launcherArgs, args []string) []string {
	flags := unattendedFlags[kind]
	if len(flags) == 0 {
		return args
	}
	has := func(word string) bool {
		return slices.ContainsFunc(flags, func(f string) bool { return word == f || strings.HasPrefix(word, f+"=") })
	}
	if slices.ContainsFunc(strings.Fields(command), has) || slices.ContainsFunc(launcherArgs, has) || slices.ContainsFunc(args, has) {
		return args
	}
	return append(slices.Clone(args), flags[0])
}

// Starter is the optional part of a Local that starts agents.
type Starter interface {
	Start(ctx context.Context, in LocalStart) (StartResult, error)
}

// Who may start agents on a machine (Shared.AllowStart): anyone in the org, the machines added by whoever
// added it, or by name a machine (like "desk"), a person (their ID, like "u_1a2b3c"), or a hire
// (its full ID, like "agent-ops/pi-1a2b3c4d"). StartNobody is
// how a person says nobody; it is never in the list. A machine may be named like one of these words,
// and is then written "machine:org" (see StartMachine).
const (
	StartOrg     = "org"
	StartMine    = "mine"
	StartNobody  = "nobody"
	startMachine = "machine:"
)

// StartMachine is how a machine is written in Shared.AllowStart: its name, or "machine:NAME" for one
// whose name is one of the list's own words.
func StartMachine(name string) string {
	if name == StartOrg || name == StartMine || name == StartNobody {
		return startMachine + name
	}
	return name
}

// StarterMachine is the machine an entry of Shared.AllowStart names, if it names one.
func StarterMachine(who string) (string, bool) {
	if name, ok := strings.CutPrefix(who, startMachine); ok {
		return name, ValidMachineName(name)
	}
	return who, who != StartOrg && who != StartMine && who != StartNobody && ValidMachineName(who)
}

// IsHireID reports whether id is a hire's full ID: its machine (agent-NAME) and its session.
func IsHireID(id string) bool {
	machine, _, ok := SplitID(id)
	return ok && IsAgentMachine(machine)
}

// ValidStarter reports whether who can be one of Shared.AllowStart.
func ValidStarter(who string) bool {
	if who == StartOrg || who == StartMine || IsPersonID(who) || IsHireID(who) {
		return true
	}
	_, ok := StarterMachine(who)
	return ok
}

// IsPersonID reports whether id is a person's ID in an org; machine names have no underscore.
func IsPersonID(id string) bool { return strings.HasPrefix(id, "u_") && len(id) > 2 }

// AllowStartHeader carries who may start agents on the daemon's machine when it connects (its
// AllowStart joined with commas, or StartNobody), so the server can tell a machine whether it is one of them.
const AllowStartHeader = "X-Context-Drop-Allow-Start"

// MayStart reports whether the machine's list of who may start agents on it has the caller in it. The
// machine's daemon decides a start with it; the server only uses it to say what that decision would be.
func MayStart(allow []string, machine string, o *Origin) bool {
	if o == nil {
		return false
	}
	for _, who := range allow {
		switch {
		case who == StartOrg:
			return true
		case who == StartMine:
			if o.Machine != "" && o.Machine == machine || o.SameOwner {
				return true
			}
		case IsPersonID(who):
			if o.Owner == who {
				return true
			}
		case IsHireID(who):
			if o.Agent == who {
				return true
			}
		default:
			// A hire's machine alone stands only for the one its name made (Origin.ByName).
			if name, ok := StarterMachine(who); ok && o.Machine == name && (!IsAgentMachine(name) || o.ByName) {
				return true
			}
		}
	}
	return false
}

// starts refuses whoever this machine does not let start agents on it. verb is what they asked to do,
// start or stop: the one list decides both.
func (s Shared) starts(o *Origin, verb string) error {
	if len(s.AllowStart) == 0 {
		return Errorf("forbidden", "%s does not let anyone %s agents on it (its owner can choose who may with `cdrop setup`)", s.Machine, verb)
	}
	if o == nil || o.Machine == "" && o.Person == "" {
		return Errorf("forbidden", "only a machine or a person in the org can %s agents on %s", verb, s.Machine)
	}
	if !MayStart(s.AllowStart, s.Machine, o) {
		return Errorf("forbidden", "%s does not let %s %s agents on it", s.Machine, firstNonEmpty(o.Machine, o.Person), verb)
	}
	return nil
}

// startScoped is the dedicated RPC for a hire's picked repositories.
func (s Shared) startScoped(ctx context.Context, in LocalStart) (StartResult, error) {
	if in.Worktree == nil || len(in.AllowedRepos) == 0 || in.Origin == nil || !IsAgentMachine(in.Origin.Machine) {
		return StartResult{}, Errorf("forbidden", "missing authenticated worktree scope")
	}
	return s.Start(ctx, in)
}

// Start starts an agent here, if the machine that asks is one this machine lets start agents: a started
// agent runs a prompt with its permissions, so nobody may unless the machine's owner said so.
func (s Shared) Start(ctx context.Context, in LocalStart) (StartResult, error) {
	if err := s.starts(in.Origin, "start"); err != nil {
		return StartResult{}, err
	}
	return s.start(ctx, in, nil)
}

func (s Shared) start(ctx context.Context, in LocalStart, scope *HireStartScope) (StartResult, error) {
	starter, ok := s.Local.(Starter)
	if !ok {
		return StartResult{}, Errorf("unsupported", "%s cannot start agents", s.Machine)
	}
	// A hire starts agents only in the folders this machine's owner gave it, and with nobody
	// at the terminal: an agent that stops to ask for permission there would wait for ever.
	in.Unattended = IsAgentMachine(in.Origin.Machine)
	if in.Unattended {
		checkDir := func(dir string) (string, error) {
			if scope == nil {
				return s.startDir(in.Origin, dir)
			}
			if dir == "" && !scope.AllFolders {
				dir = scope.Folders[0]
			}
			if dir == "" || scope.permits(dir) {
				return dir, nil
			}
			return "", Errorf("folder", "the requested folder is outside the approved hire scope")
		}
		dir, err := checkDir(in.Dir)
		if err != nil {
			return StartResult{}, err
		}
		in.Dir = dir
		if in.Worktree != nil {
			in.allowRepo = func(root string) error {
				if _, err := checkDir(root); err != nil {
					return err
				}
				if len(in.AllowedRepos) > 0 {
					remote, _ := folderOrigin(ctx, root)
					repo := githubOrigin(remote)
					if repo == "" || !slices.Contains(in.AllowedRepos, repo) {
						return Errorf("forbidden", "the worktree origin must be an attached github.com repository")
					}
				}
				return nil
			}
		}
		if err := s.agentOptions(in.Origin, in.StartOptions, scope); err != nil {
			return StartResult{}, err
		}
	}
	return starter.Start(ctx, in)
}

// agentOptions refuses the options a hire may not start an agent with here. It picks
// where in the multiplexer the agent opens, how long it waits, and a launcher by name, never a command
// line: that runs whatever it says. Arguments of its own, which can take an agent outside the folders it
// was given (another directory, another sandbox) or to another model, it gives only where the machine's
// owner let it (`cdrop hire start-here NAME --args`). A start on local inference is held to that alone:
// the launcher's flag and model, and nothing that could choose another model or provider.
func (s Shared) agentOptions(origin *Origin, o StartOptions, scope *HireStartScope) error {
	name := strings.TrimPrefix(origin.Machine, AgentPrefix)
	if o.Command != "" {
		return Errorf("forbidden", "a hire does not choose the command line an agent starts with on %s; it names a launcher (%s)", s.Machine, strings.Join(agents.Launchers, ", "))
	}
	if err := agents.ValidLauncher(o.Launcher, o.LauncherArgs); err != nil {
		return Errorf("bad_request", "%v", err)
	}
	if flag, model, rest := agents.LocalInference(o.Launcher, o.LauncherArgs); flag != "" {
		if len(rest) > 0 || len(o.Args) > 0 {
			return Errorf("bad_request", "an agent started on local inference (%s %s%s) takes no other arguments from a hire: one could choose a hosted model or provider", o.Launcher, flag, prefixed(" ", model))
		}
		return nil
	}
	if (len(o.LauncherArgs) > 0 || len(o.Args) > 0) && !(scope != nil && scope.Args || scope == nil && s.startArgs(origin)) {
		if scope != nil {
			return Errorf("forbidden", "the approved hire scope does not allow launch arguments")
		}
		return Errorf("forbidden", "%s lets %s start agents, but not with arguments of its own: its owner lets it with `cdrop hire start-here %s --args`", s.Machine, name, name)
	}
	return nil
}

// startArgs reports whether the machine's owner let a hire give the agents it starts here
// arguments of their own: by its full ID, or by its machine's name for the agent its name made (Origin.ByName).
func (s Shared) startArgs(o *Origin) bool {
	if s.StartArgs == nil {
		return false
	}
	return o.Agent != "" && s.StartArgs(o.Agent) || o.ByName && s.StartArgs(o.Machine)
}

func prefixed(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}

// startDir is the folder a hire's agent starts in: the one it named, which has to be one of
// the folders it was given here or below one, or with none named the first of them. A folder that leads
// out of them through a symlink is refused as the folder it leads to. A refusal's code is "folder": the
// agent is let in, so it is not the machine's list that has to change.
func (s Shared) startDir(o *Origin, dir string) (string, error) {
	name := strings.TrimPrefix(o.Machine, AgentPrefix)
	given := s.startFolders(o).Folders
	if len(given) == 0 {
		return "", Errorf("folder", "%s lets %s start agents, but has not said in which folders: its owner names them with `cdrop hire start-here %s DIR` there", s.Machine, name, name)
	}
	if dir == "" {
		return given[0], nil
	}
	only := Errorf("folder", "%s lets %s start agents only in %s, and below them", s.Machine, name, strings.Join(given, ", "))
	if !filepath.IsAbs(dir) {
		return "", only
	}
	dir = filepath.Clean(dir)
	within := func(path string) bool {
		return slices.ContainsFunc(given, func(g string) bool {
			return slices.ContainsFunc(FolderPaths(filepath.Clean(g)), func(p string) bool {
				rel, err := filepath.Rel(p, path)
				return err == nil && (rel == "." || filepath.IsLocal(rel))
			})
		})
	}
	if !within(dir) {
		return "", only
	}
	// Where it leads is what counts: a link inside a given folder may point anywhere.
	if real, err := filepath.EvalSymlinks(dir); err == nil && !within(real) {
		return "", only
	}
	return dir, nil
}

// startFolders are the folders a hire starts agents in here: the ones its owner named for it, by
// its full ID or, for the one its name made (Origin.ByName), by its machine, or with none named the ones this
// machine shares.
func (s Shared) startFolders(o *Origin) StartPlace {
	if s.StartIn != nil {
		for _, who := range []string{o.Agent, o.Machine} {
			if who == "" || who == o.Machine && !o.ByName {
				continue
			}
			if named := s.StartIn(who); len(named) > 0 {
				return StartPlace{Folders: named, Named: true}
			}
		}
	}
	out := StartPlace{Folders: []string{}}
	if s.Folders != nil {
		out.Folders = append(out.Folders, s.Folders()...)
	}
	return out
}

// StartsIn says where the hire that asks starts agents here, if this machine lets it start
// any: who may not is told no more than that.
func (s Shared) StartsIn(ctx context.Context, in LocalStartsIn) (StartPlace, error) {
	if err := s.starts(in.Origin, "start"); err != nil {
		return StartPlace{}, err
	}
	if !IsAgentMachine(in.Origin.Machine) {
		return StartPlace{}, Errorf("bad_request", "only a hire starts agents in the folders it was given")
	}
	place := s.startFolders(in.Origin)
	place.FolderDetails = in.folderDetails(ctx, place.Folders, statStartFolder)
	return place, nil
}

// A blocked filesystem syscall can outlive its request. Bound the number of workers
// across requests and return the grant list without details when they are all busy.
var folderProbeSlots = make(chan struct{}, 4)

func (in LocalStartsIn) folderDetails(ctx context.Context, paths []string, stat func(string) (FolderInfo, bool)) []FolderInfo {
	if !in.Details || len(paths) == 0 || ctx.Err() != nil {
		return nil
	}
	select {
	case folderProbeSlots <- struct{}{}:
	default:
		return nil
	}
	// The server waits five seconds for the entire reply.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// Publish each completed check so a timeout can return a snapshot even when
	// the worker is blocked inside the filesystem.
	var mu sync.Mutex
	var details []FolderInfo
	done := make(chan struct{})
	go func(paths []string) {
		defer func() { <-folderProbeSlots }()
		defer close(done)
		for _, path := range paths {
			if ctx.Err() != nil {
				return
			}
			if folder, ok := stat(path); ok {
				mu.Lock()
				details = append(details, folder)
				mu.Unlock()
			}
		}
		// Check every folder's availability before spending time on Git.
		for i, folder := range details {
			if ctx.Err() != nil {
				return
			}
			if folder.Exists {
				repo, noOrigin := startFolderRepo(ctx, folder.Path)
				mu.Lock()
				details[i].Repo, details[i].NoOrigin = repo, noOrigin
				mu.Unlock()
			}
		}
	}(slices.Clone(paths))
	select {
	case <-done:
		return details
	case <-ctx.Done():
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(details)
	}
}

func statStartFolder(path string) (FolderInfo, bool) {
	folder := FolderInfo{Path: path}
	info, err := os.Stat(path)
	if err != nil {
		return folder, errors.Is(err, fs.ErrNotExist)
	}
	folder.Exists = info.IsDir()
	return folder, true
}

// startFolderRepo returns a displayable origin, or noOrigin when absence is confirmed.
func startFolderRepo(ctx context.Context, path string) (repo string, noOrigin bool) {
	raw, missing := folderOrigin(ctx, path)
	return originRepo(raw), missing
}

func folderOrigin(ctx context.Context, path string) (string, bool) {
	if ctx.Err() != nil || !filepath.IsAbs(path) {
		return "", false
	}
	// The root is an anywhere grant, not a repo to inspect. Check the resolved path too.
	real, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.Dir(real) == real {
		return "", false
	}
	if _, err := os.Lstat(filepath.Join(real, ".git")); err != nil {
		return "", errors.Is(err, fs.ErrNotExist)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// An explicit .git accepts a worktree or submodule gitfile but does not discover a repo
	// above the granted folder. Do not let the daemon's environment redirect this lookup.
	cmd := exec.CommandContext(ctx, "git", "-C", real, "--git-dir=.git", "remote", "get-url", "origin")
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_CONFIG", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS":
			return true
		}
		return false
	})
	cmd.Env = append(cmd.Env, "LC_ALL=C")
	cmd.WaitDelay = 100 * time.Millisecond
	raw, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		return "", ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 2 &&
			strings.TrimSpace(string(exit.Stderr)) == "error: No such remote 'origin'"
	}
	return strings.TrimSpace(string(raw)), false
}

var (
	repoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	scpRepo  = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+@)?(?:[A-Za-z0-9._-]+|\[[A-Fa-f0-9:]+\]):(.+)$`)
)

// githubOrigin is used for authorization. Listing a folder can omit the host, but
// accepting a granted repository requires matching both the host and the name.
func githubOrigin(remote string) string {
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || !strings.EqualFold(u.Hostname(), "github.com") || (u.Scheme != "https" && u.Scheme != "ssh") || (u.Port() != "" && !(u.Scheme == "https" && u.Port() == "443") && !(u.Scheme == "ssh" && u.Port() == "22")) || u.RawQuery != "" || u.Fragment != "" {
			return ""
		}
	} else {
		host, _, ok := strings.Cut(remote, ":")
		if !ok || !strings.EqualFold(strings.TrimPrefix(host, "git@"), "github.com") {
			return ""
		}
	}
	return strings.ToLower(originRepo(remote))
}

// originRepo returns only a two-part repo name, never the host, credentials or raw URL.
func originRepo(remote string) string {
	var path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "ssh") {
			return ""
		}
		path = u.EscapedPath()
	} else {
		parts := scpRepo.FindStringSubmatch(remote)
		// A single letter before the colon can be a Windows drive, not a host.
		if parts == nil || (len(remote) >= 2 && remote[1] == ':') {
			return ""
		}
		path = parts[1]
	}
	path = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/"), ".git")
	if !repoName.MatchString(path) {
		return ""
	}
	owner, repo, _ := strings.Cut(path, "/")
	if owner == "." || owner == ".." || repo == "." || repo == ".." {
		return ""
	}
	return path
}

// Start starts an agent in a multiplexer, adds it to the agents this machine shares so whoever started
// it can reach it, and sends it the prompt.
func (m Machine) Start(ctx context.Context, in LocalStart) (StartResult, error) {
	dir := in.Dir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return StartResult{}, err
		}
		dir = home
	}
	if !filepath.IsAbs(dir) {
		return StartResult{}, Errorf("bad_request", "%q is not an absolute directory", dir)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return StartResult{}, Errorf("bad_request", "%s is not a directory on %s", dir, m.Name)
	}
	kind := strings.ToLower(in.Kind)
	// What the caller names wins over this machine's launch_in and launch_command.
	mux := strings.ToLower(in.In)
	if mux != "" && agents.LaunchApp(mux) == "" && !slices.Contains(agents.Multiplexers, mux) {
		return StartResult{}, Errorf("bad_request", "--in %s: an agent started from another machine opens in %s, t3, or the Codex desktop app", in.In, strings.Join(agents.Multiplexers, ", "))
	}
	// An app takes a folder, a name and a prompt. What asks for more than that needs a terminal.
	terminal := in.Worktree != nil || in.Command != "" || in.Launcher != "" || !in.At().IsZero()
	// The machine's own launch_in may be an app too: only a start it can make just as asked goes there.
	if mux == "" {
		mux = m.LaunchIn
		if agents.LaunchApp(mux) != "" && (terminal || len(in.Args) > 0 || in.Unattended || !agents.StartsUnattended(kind, mux, in.Prompt)) {
			mux = ""
		}
	}
	app := agents.LaunchApp(mux)
	switch {
	case app != "" && !agents.StartsUnattended(kind, mux, in.Prompt):
		return StartResult{}, Errorf("bad_request", "--in %s: that app needs a prompt it can send itself, or someone at %s", mux, m.Name)
	case app != "" && terminal:
		return StartResult{}, Errorf("bad_request", "--in %s takes no worktree, launch command, launcher, session, window, or pane", mux)
	}
	if err := agents.ValidLauncher(in.Launcher, in.LauncherArgs); err != nil {
		return StartResult{}, Errorf("bad_request", "%v", err)
	}
	if in.Launcher != "" && in.Command != "" {
		return StartResult{}, Errorf("bad_request", "start it with a launcher or a launch command, not both")
	}
	// A launcher named is the one used, or nothing starts: this machine's own command for the kind is
	// not a stand-in for it.
	command := firstNonEmpty(in.Command, m.LaunchCommands[kind], m.LaunchCommand)
	if in.Launcher != "" || app != "" {
		command = ""
	}
	newEnv, providers := m.NewEnv, m.Providers
	if newEnv == nil {
		newEnv = agents.NewEnv
	}
	if providers == nil {
		providers = agents.Providers
	}
	if in.Launcher != "" {
		env, err := newEnv()
		if err != nil {
			return StartResult{}, err
		}
		if _, err := agents.LauncherPath(env, in.Launcher); err != nil {
			return StartResult{}, Errorf("launcher_missing", "%s cannot start %s through %s: %v", m.Name, kind, in.Launcher, err)
		}
	}
	timeout := m.StartTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if in.Timeout != nil {
		timeout = min(max(*in.Timeout, 0), MaxStartTimeout)
	}
	args := in.Args
	if in.Unattended {
		args = unattended(kind, command, in.LauncherArgs, args)
	}
	began := time.Now()
	if app != "" {
		return m.startInApp(ctx, newEnv, providers, in, agents.LaunchOptions{Kind: kind, Dir: dir, Name: in.Name, Mux: app, Args: in.Args, Prompt: in.Prompt, Timeout: timeout})
	}
	res, err := agents.Launch(ctx, newEnv, providers(), agents.LaunchOptions{
		Kind: kind, Dir: dir, Worktree: in.Worktree, AllowRepo: in.allowRepo, Name: in.Name, Mux: mux, At: in.At(), Command: command,
		Launcher: in.Launcher, LauncherArgs: in.LauncherArgs, Args: args,
		Prompt: in.Prompt, ReplyTo: in.ReplyTo, Trust: in.Trust, Timeout: timeout,
		// An agent that asked for it, from another machine or the org's server, has it as its helper.
		StartedBy: agents.Starter{ID: in.ReplyTo},
	})
	out := StartResult{WorktreeResult: res.WorktreeResult, Status: res.Status, Screen: res.Screen, Mux: res.Mux, Pane: res.Pane, Session: res.Location.Session, Applied: in.Names()}
	if err != nil {
		var refusal *Error
		if errors.As(err, &refusal) {
			return out, refusal
		}
		// The pane may be open all the same; say where, as below.
		e := Errorf("start_failed", "%v", err)
		e.Mux, e.Pane = res.Mux, res.Pane
		return out, e
	}
	// Some agents get the prompt on their command line, so it is sent once they launch. What the agent
	// makes of its arguments counts those a launcher passes on to it as well.
	agentArgs := agents.AgentArgs(in.Launcher, in.LauncherArgs, in.Args)
	atLaunch := agents.PromptAtLaunch(kind, agentArgs)
	out.Sent = atLaunch && in.Prompt != ""
	if !res.Registered {
		if in.Unattended && (res.Status == agents.LaunchNotRegistered || res.Status == agents.LaunchWaitingForSetup) {
			// No agent confirmed delivery. The daemon drops the result (including Screen) on error.
			out.Sent = false
			return out, nil
		}
		if in.Prompt != "" && !atLaunch {
			e := Errorf("start_failed", "started %s in %s pane %s, but it did not appear within %s (%s); the prompt was not sent", kind, res.Mux, res.Pane, timeout, res.Status)
			e.Mux, e.Pane = res.Mux, res.Pane
			return out, e
		}
		return out, nil
	}
	s := res.Session
	if err := m.share(ctx, newEnv, providers, s); err != nil {
		return out, Errorf("start_failed", "started %s/%s, but could not share it: %v", m.Name, s.ID, err)
	}
	out.ID = m.Name + "/" + s.ID
	if res.Status != agents.LaunchRegistered {
		// The agent is up and shared; the caller gets its ID and sees Sent is false.
		return out, nil
	}
	if in.Prompt != "" && atLaunch && len(agentArgs) > 0 {
		// On its command line the prompt is in the transcript as soon as there is one, so it cannot be
		// counted apart from an earlier copy. A new session holds none, but arguments can resume one, and
		// what they mean is the agent's to say; the session itself shows it, by holding something from
		// before this launch.
		held, err := m.Read(ctx, LocalRead{ID: s.ID, ReadOptions: ReadOptions{All: true}})
		out.PriorUnknown = (err != nil && !errors.Is(err, fs.ErrNotExist)) || heldBefore(held.Entries, in.Prompt, began)
	}
	if in.Prompt != "" && !atLaunch {
		env, err := newEnv()
		if err != nil {
			return out, err
		}
		ps := providers()
		idx := agents.Discover(ctx, env, ps)
		// A resumed session may already hold this prompt; the reply to it is a match beyond these. If they
		// cannot be counted, the prompt is not sent: the caller could take an earlier answer for its reply.
		before, err := m.Read(ctx, LocalRead{ID: s.ID, ReadOptions: ReadOptions{All: true}})
		if out.Prior, err = priorSent(before.Entries, in.Prompt, err); err != nil {
			return out, Errorf("start_failed", "started %s, but could not tell what it already held, so the prompt was not sent: %v", out.ID, err)
		}
		got, _, err := agents.Send(ctx, env, ps, idx, s, in.Prompt, agents.SendOptions{From: in.From, ReplyTo: in.ReplyTo})
		if err != nil {
			return out, Errorf("start_failed", "started %s but sending the prompt failed: %v", out.ID, err)
		}
		// The first message can change a Pi session's ID; report the one that stays live.
		got = agents.Settle(ctx, newEnv, ps, got, 30*time.Second, 0)
		if got.ID != "" && got.ID != s.ID {
			out.ID = m.Name + "/" + got.ID
			if err := m.share(ctx, newEnv, providers, got); err != nil {
				return out, Errorf("start_failed", "started %s, but could not share it: %v", out.ID, err)
			}
		}
	}
	out.Sent = in.Prompt != ""
	return out, nil
}

// startInApp starts an agent in an app that sends the prompt itself, and shares it.
func (m Machine) startInApp(ctx context.Context, newEnv func() (*agents.Env, error), providers func() []agents.Provider, in LocalStart, opts agents.LaunchOptions) (StartResult, error) {
	// An agent that asked for it is named, so the new one knows the message is not its user's.
	if line := agents.SenderLine(agents.SendOptions{From: in.From, ReplyTo: in.ReplyTo}); line != "" {
		opts.Prompt = line + "\n\n" + opts.Prompt
	}
	res, err := agents.LaunchInApp(ctx, newEnv, providers(), opts)
	out := StartResult{Status: res.Status, Mux: res.Mux, Pane: res.Pane, Applied: in.Names()}
	if err != nil {
		return out, Errorf("start_failed", "%v", err)
	}
	out.Sent = true
	if !res.Registered {
		if opts.Timeout > 0 {
			return out, Errorf("start_failed", "started %s in %s, but it did not appear within %s, so it is not shared", opts.Kind, agents.AppLabel(opts.Mux), opts.Timeout)
		}
		return out, nil
	}
	if err := m.share(ctx, newEnv, providers, res.Session); err != nil {
		return out, Errorf("start_failed", "started %s/%s, but could not share it: %v", m.Name, res.Session.ID, err)
	}
	out.ID = m.Name + "/" + res.Session.ID
	return out, nil
}

// share puts a started session on the org's network and follows the process that holds it, so the
// agent stays shared when its session changes (a /clear, or a Pi session taking its file's ID).
func (m Machine) share(ctx context.Context, newEnv func() (*agents.Env, error), providers func() []agents.Provider, s agents.Session) error {
	if m.Home == "" {
		return nil
	}
	now := time.Now().UTC()
	change := SharedChange{Add: []AddedAgent{{ID: s.ID, Added: now}}}
	if env, err := newEnv(); err == nil {
		idx := agents.Discover(ctx, env, providers())
		if proc, ok := agents.Holder(ctx, env, idx, s); ok {
			change.Follow = []SharedProcess{{PID: proc.PID, Started: proc.Start, Added: now, Session: s.ID}}
		}
	}
	return SaveShared(m.Home, func(string) bool { return true }, now, change)
}

// priorSent is how many messages already hold the prompt, given a read of the session before it is sent. A
// session with no transcript file yet is a new one, which holds none; any other failure is not an answer.
func priorSent(entries []Entry, prompt string, readErr error) (int, error) {
	switch {
	case readErr == nil:
		return CountSent(entries, prompt), nil
	case errors.Is(readErr, fs.ErrNotExist):
		return 0, nil
	}
	return 0, readErr
}

// heldBefore reports whether a session started with prompt on its command line, in a launch that began at
// began, holds anything from before it: a session the launch resumed, not one it made. A new session opens
// with the prompt, holds it once, and has nothing dated before the launch (by this machine's clock, which
// also stamped the transcript; compared by the second, as some agents record no finer). Some agents leave
// a message undated, so a missing time alone says nothing: the order and the count do.
func heldBefore(entries []Entry, prompt string, began time.Time) bool {
	began = began.Truncate(time.Second)
	first := true
	for _, e := range entries {
		if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil && t.Before(began) {
			return true
		}
		if first && (e.Type == "user" || e.Type == "assistant") {
			first = false
			if !isSent(e, prompt) {
				return true
			}
		}
	}
	return CountSent(entries, prompt) > 1
}
