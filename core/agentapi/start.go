package agentapi

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"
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

// CallStart starts an agent on a daemon.
const CallStart = "start"

// StartOptions are how the caller wants an agent started on another machine, as `cdrop start` takes them
// on its own. Each one left empty is that machine's choice: its launch_in, its launch_command, a new
// window, no arguments, and a minute to appear.
type StartOptions struct {
	Worktree *WorktreeSpec `json:"worktree,omitempty"`
	// In is the multiplexer (tmux, herdr, or rex), or an app that can start the agent with nobody there
	// (StartsUnattended).
	In string `json:"in,omitempty"`
	// Command is the command line that starts the agent instead of its bare executable; "{agent}"
	// becomes the agent's name, so "dari {agent}" runs `dari claude`.
	Command string `json:"command,omitempty"`
	// Session, Window, and Pane name where in the multiplexer to open it, in the multiplexer's own terms. With none
	// named the machine picks the session (DefaultPlace).
	Session string `json:"session,omitempty"`
	Window  string `json:"window,omitempty"`
	Pane    string `json:"pane,omitempty"`
	// Launcher is a launcher the agent starts through, one of Launchers, and LauncherArgs the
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

// AppearWithin is the timeout asked for, zero when none is.
func (o StartOptions) AppearWithin() time.Duration {
	if o.Timeout == nil {
		return 0
	}
	return *o.Timeout
}

// StartRequest is the input of `start`: an agent to start on another machine.
type StartRequest struct {
	Repo  string `json:"repo,omitempty"`
	Model string `json:"model,omitempty"`
	// Machine is the machine to start it on.
	Machine string `json:"machine"`
	// Kind is claude, codex, pi, opencode, or agy.
	Kind string `json:"kind"`
	// Dir is an absolute directory on that machine; empty is its owner's home directory.
	Dir    string `json:"dir,omitempty"`
	Name   string `json:"name,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	// Trust accepts a folder-trust prompt, which nobody on that machine is there to answer.
	Trust bool `json:"trust,omitempty"`
	// Agent is the starting agent's session on the calling machine, if an agent starts it.
	Agent string `json:"agent,omitempty"`
	StartOptions
}

// StartResult is what a remote start returns.
type StartResult struct {
	WorktreeResult
	// ID is the new agent's org ID, like laptop/cc-1234abcd; empty when it did not appear in time.
	ID     string `json:"id,omitempty"`
	Status string `json:"status"`
	Screen string `json:"screen,omitempty"`
	Mux    string `json:"mux,omitempty"`
	Pane   string `json:"pane,omitempty"`
	// Session is the multiplexer session the pane opened in (herdr: its workspace), by its name: the one
	// asked for, or the one the machine picked.
	Session string `json:"session,omitempty"`
	// Sent says whether the prompt was delivered.
	Sent bool `json:"sent,omitempty"`
	// Prior is how many messages in the agent's transcript already held Prompt when it was sent (a
	// resumed session may have been asked the same words), so a wait for the reply counts only a match
	// beyond them (ReplyAfter).
	Prior int `json:"prior,omitempty"`
	// PriorUnknown is set when the prompt went on the agent's command line and the session it started
	// holds something from before the launch (its arguments resumed one) or could not be read, so an
	// earlier copy of the prompt cannot be told from this one: there is no reply to wait for.
	PriorUnknown bool `json:"prior_unknown,omitempty"`
}

// LocalStart is the input of the calls that start an agent on a daemon.
type LocalStart struct {
	Kind    string `json:"kind"`
	Dir     string `json:"dir,omitempty"`
	Name    string `json:"name,omitempty"`
	Prompt  string `json:"prompt,omitempty"`
	Trust   bool   `json:"trust,omitempty"`
	ReplyTo string `json:"reply_to,omitempty"`
	// Origin is who asked for it, which the daemon accepts or refuses as it does a message.
	Origin *Origin `json:"origin,omitempty"`
	// Unattended starts the agent so that it asks nobody for permission: nobody is at its terminal. The
	// machine sets it itself, for an agent a hire starts; what a caller sends is not read.
	Unattended bool `json:"-"`
	// AllowedRepos, when set, are the only repositories a hire may start in a worktree of.
	AllowedRepos []string             `json:"allowed_repos,omitempty"`
	HireScope    *AuthorizedHireStart `json:"hire_scope,omitempty"`
	// AllowRepo says why a worktree may not be made in the repository at a path; nil lets any. The machine
	// sets it itself, as it does Unattended.
	AllowRepo func(string) error `json:"-"`
	StartOptions
}

// Starter is the optional part of a Local that starts agents.
type Starter interface {
	Start(ctx context.Context, in LocalStart) (StartResult, error)
}

// Who may start agents on a machine, as its allow-start list says: anyone in the org, the machines added by whoever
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

// StartMachine is how a machine is written in an allow-start list: its name, or "machine:NAME" for one
// whose name is one of the list's own words.
func StartMachine(name string) string {
	if name == StartOrg || name == StartMine || name == StartNobody {
		return startMachine + name
	}
	return name
}

// StarterMachine is the machine an entry of an allow-start list names, if it names one.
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

// ValidStarter reports whether who can be an entry of an allow-start list.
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

// CallStartsIn asks a machine where a hire starts agents on it.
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

// The calls that carry an owner-approved scope: the daemon takes them by that scope, not by the machine's
// own list of who may start agents. Only the org's server relays them.
const (
	CallHireStart    = "hire_start"
	CallHireStartsIn = "hire_starts_in"
	CallHireSessions = "hire_sessions"
)

// HireStartScope is the owner-approved launch scope attached by the server, not by a caller.
type HireStartScope struct {
	StopOwn    bool     `json:"stop_own,omitempty"`
	Folders    []string `json:"folders"`
	AllFolders bool     `json:"all_folders"`
	Args       bool     `json:"args"`
}

// AuthorizedHireStart is relayed only to the daemon holding the targeted joined credential.
// A delayed RPC must not apply to a different computer that joins under the same name.
type AuthorizedHireStart struct {
	HireStartScope
	TargetCredentialHash string `json:"target_credential_hash"`
}

func (s HireStartScope) Validate() bool {
	if s.AllFolders {
		return len(s.Folders) == 0
	}
	if len(s.Folders) == 0 || len(s.Folders) > 32 {
		return false
	}
	for _, p := range s.Folders {
		if len(p) > 1024 || !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" || strings.ContainsAny(p, "\x00\n\r") {
			return false
		}
	}
	return true
}

func (s HireStartScope) Permits(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	if s.AllFolders {
		return true
	}
	// The lexical request must lie beneath an approved path, and its resolved
	// location beneath that same path's resolved root. Do not permit symlink escapes.
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	within := func(root, path string) bool {
		rel, err := filepath.Rel(root, path)
		return err == nil && (rel == "." || filepath.IsLocal(rel))
	}
	return slices.ContainsFunc(s.Folders, func(folder string) bool {
		if !within(folder, path) {
			return false
		}
		root, err := filepath.EvalSymlinks(folder)
		return err == nil && within(root, real)
	})
}

// HireStarter is a Local that takes the starts a hire makes within the scope its owner approved.
type HireStarter interface {
	StartHire(context.Context, LocalStart) (StartResult, error)
	HireStartsIn(context.Context, LocalStartsIn) (StartPlace, error)
	HireSessions(context.Context, LocalSessions) (SessionsResult, error)
}
