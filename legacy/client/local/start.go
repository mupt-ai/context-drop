package local

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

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

// authorizeStart refuses whoever this machine does not let start agents on it. verb is what they asked to do,
// start or stop: the one list decides both.
func (s Shared) authorizeStart(o *agentapi.Origin, verb string) error {
	if len(s.AllowStart) == 0 {
		return agentapi.Errorf("forbidden", "%s does not let anyone %s agents on it (its owner can choose who may with `cdrop setup`)", s.Machine, verb)
	}
	if o == nil || o.Machine == "" && o.Owner == "" {
		return agentapi.Errorf("forbidden", "only a machine or a person in the org can %s agents on %s", verb, s.Machine)
	}
	if !agentapi.MayStart(s.AllowStart, s.Machine, o) {
		return agentapi.Errorf("forbidden", "%s does not let %s %s agents on it", s.Machine, cmp.Or(o.Machine, o.Person), verb)
	}
	return nil
}

// Start starts an agent here, if the machine that asks is one this machine lets start agents: a started
// agent runs a prompt with its permissions, so nobody may unless the machine's owner said so.
func (s Shared) Start(ctx context.Context, in agentapi.LocalStart) (agentapi.StartResult, error) {
	if err := s.authorizeStart(in.Origin, "start"); err != nil {
		return agentapi.StartResult{}, err
	}
	return s.start(ctx, in, nil)
}

func (s Shared) start(ctx context.Context, in agentapi.LocalStart, scope *agentapi.HireStartScope) (agentapi.StartResult, error) {
	starter, ok := s.Local.(agentapi.Starter)
	if !ok {
		return agentapi.StartResult{}, agentapi.Errorf("unsupported", "%s cannot start agents", s.Machine)
	}
	// A hire starts agents only in the folders this machine's owner gave it, and with nobody
	// at the terminal: an agent that stops to ask for permission there would wait for ever.
	in.Unattended = agentapi.IsAgentMachine(in.Origin.Machine)
	if in.Unattended {
		checkDir := func(dir string) (string, error) {
			if scope == nil {
				return s.startDir(in.Origin, dir)
			}
			if dir == "" && !scope.AllFolders {
				dir = scope.Folders[0]
			}
			if dir == "" || scope.Permits(dir) {
				return dir, nil
			}
			return "", agentapi.Errorf("folder", "the requested folder is outside the approved hire scope")
		}
		dir, err := checkDir(in.Dir)
		if err != nil {
			return agentapi.StartResult{}, err
		}
		in.Dir = dir
		if in.Worktree != nil {
			in.AllowRepo = func(root string) error {
				if _, err := checkDir(root); err != nil {
					return err
				}
				if len(in.AllowedRepos) > 0 {
					remote, _ := folderOrigin(ctx, root)
					repo := githubOrigin(remote)
					if repo == "" || !slices.Contains(in.AllowedRepos, repo) {
						return agentapi.Errorf("forbidden", "the worktree origin must be an attached github.com repository")
					}
				}
				return nil
			}
		}
		if err := s.agentOptions(in.Origin, in.StartOptions, scope); err != nil {
			return agentapi.StartResult{}, err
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
func (s Shared) agentOptions(origin *agentapi.Origin, o agentapi.StartOptions, scope *agentapi.HireStartScope) error {
	name := strings.TrimPrefix(origin.Machine, agentapi.AgentPrefix)
	if o.Command != "" {
		return agentapi.Errorf("forbidden", "a hire does not choose the command line an agent starts with on %s; it names a launcher (%s)", s.Machine, strings.Join(agentapi.Launchers, ", "))
	}
	if err := agentapi.ValidLauncher(o.Launcher, o.LauncherArgs); err != nil {
		return agentapi.Errorf("bad_request", "%v", err)
	}
	if flag, model, rest := agents.LocalInference(o.Launcher, o.LauncherArgs); flag != "" {
		if len(rest) > 0 || len(o.Args) > 0 {
			return agentapi.Errorf("bad_request", "an agent started on local inference (%s %s%s) takes no other arguments from a hire: one could choose a hosted model or provider", o.Launcher, flag, prefixed(" ", model))
		}
		return nil
	}
	switch {
	case len(o.LauncherArgs) == 0 && len(o.Args) == 0:
		return nil
	case scope != nil && !scope.Args:
		return agentapi.Errorf("forbidden", "the approved hire scope does not allow launch arguments")
	case scope == nil && !s.startArgs(origin):
		return agentapi.Errorf("forbidden", "%s lets %s start agents, but not with arguments of its own: its owner lets it with `cdrop hire start-here %s --args`", s.Machine, name, name)
	}
	return nil
}

// startArgs reports whether the machine's owner let a hire give the agents it starts here
// arguments of their own: by its full ID, or by its machine's name for the agent its name made (Origin.ByName).
func (s Shared) startArgs(o *agentapi.Origin) bool {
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

// placement is where in the multiplexer the options open the agent.
func placement(o agentapi.StartOptions) agents.Placement {
	return agents.Placement{Session: o.Session, Window: o.Window, Pane: o.Pane}
}

func validateHireStart(o *agentapi.Origin, scope *agentapi.AuthorizedHireStart) error {
	if o == nil || !agentapi.IsHireID(o.Agent) || !strings.HasPrefix(o.Agent, o.Machine+"/") || scope == nil || !scope.Validate() {
		return agentapi.Errorf("forbidden", "missing authenticated hire launch scope")
	}
	return nil
}

func (s Shared) StartHire(ctx context.Context, in agentapi.LocalStart) (agentapi.StartResult, error) {
	if err := validateHireStart(in.Origin, in.HireScope); err != nil {
		return agentapi.StartResult{}, err
	}
	return s.start(ctx, in, &in.HireScope.HireStartScope)
}

func (s Shared) HireStartsIn(ctx context.Context, in agentapi.LocalStartsIn) (agentapi.StartPlace, error) {
	if err := validateHireStart(in.Origin, in.HireScope); err != nil {
		return agentapi.StartPlace{}, err
	}
	folders := in.HireScope.Folders
	if in.HireScope.AllFolders {
		folders = []string{"/"}
	}
	return agentapi.StartPlace{Folders: folders, Named: true, FolderDetails: folderDetails(ctx, in, folders, statStartFolder)}, nil
}

func (s Shared) HireSessions(ctx context.Context, in agentapi.LocalSessions) (agentapi.SessionsResult, error) {
	if err := validateHireStart(in.Origin, in.HireScope); err != nil {
		return agentapi.SessionsResult{}, err
	}
	return s.sessions(ctx, in)
}
