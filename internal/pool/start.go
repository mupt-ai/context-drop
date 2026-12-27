package pool

import (
	"context"
	"slices"
	"strings"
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
