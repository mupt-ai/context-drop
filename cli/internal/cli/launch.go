package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

func newStartCommand() *cobra.Command {
	var dir, name, in, command, prompt, machine string
	var tree agents.WorktreeSpec
	var at agents.Placement
	var wait, asJSON, trust, share bool
	var timeout, waitTimeout time.Duration
	cmd := &cobra.Command{
		Use:   "start AGENT --name NAME [-- AGENT_ARGS...]",
		Short: "Start an agent in a tmux window, herdr tab, or rex block, or in an app",
		Long: "Start claude, codex, pi, opencode, muse, or agy in a new tmux window, herdr tab, or rex block, wait until it\n" +
			"appears in `cdrop list`, and print its ID.\n\n" +
			"For a connected cloud provider, use `cdrop start PROVIDER --name NAME --prompt TEXT` without a machine.\n\n" +
			"--name is required in a multiplexer: " + nameHelp + ".\n" +
			"It labels the tmux window, the herdr tab, or the rex window start opens and the agent's block in it;\n" +
			"a split into a window already there (--window or --pane) labels only the block, and the window keeps\n" +
			"its label. In an app it is optional, and titles a T3 Code or Codex desktop thread.\n\n" +
			"--in picks the multiplexer; the default is launch_in in ~/.context-drop/config.toml, then the one you are\n" +
			"running inside, then whichever is installed. Arguments after -- go to the agent.\n\n" +
			"--session, --window, and --pane name where to open it, in the multiplexer's own terms (rex session, window,\n" +
			"block; tmux session, window, pane; herdr workspace, tab, pane), by ID or label. --session alone opens a new\n" +
			"window (herdr: tab) there; --window or --pane opens a new pane split beside it. Nothing existing is typed into.\n" +
			"The session has to exist: one that does not is refused with the names of those that do, which\n" +
			"`cdrop machines sessions` lists, here or with a machine's name for another machine.\n\n" +
			"With no place named, start picks the session and says which:\n" +
			"  rex    the session labelled like the folder the agent starts in, or like a folder above it, or like the\n" +
			"         repository its git worktree belongs to; with no such session, your own when you run in a rex block,\n" +
			"         and otherwise the session \"context-drop\", which is made when there is none\n" +
			"  tmux   the session \"context-drop\", which is made when there is none\n" +
			"  herdr  herdr's active workspace, or a workspace \"context-drop\", which is made when herdr has none\n\n" +
			"If the agent stops at a folder-trust or first-run screen, start says so and keeps waiting until --timeout\n" +
			"so you can answer it. --trust answers a folder-trust prompt by choosing to trust the folder.\n\n" +
			"--command (or launch_command in config) is the command line that starts the agent instead of its bare\n" +
			"executable; {agent} becomes the agent name, so launch_command = \"wrapper {agent}\" runs `wrapper claude`,\n" +
			"`wrapper codex`, and so on. An agent's own entry under [launch_commands] comes before it\n" +
			"(codex = \"codex --yolo\"). The agent kind still decides how the session is found.\n\n" +
			"--prompt sends a first message once the agent is up (OpenCode, Codex, and Antigravity receive it on their\n" +
			"command line, because they only create a session when they get one). --share puts the agent on the org's network as soon as it is\n" +
			"up, as `cdrop share` does.\n\n" +
			"--machine NAME starts it on another machine in the org instead, if that machine's owner allowed it with\n" +
			"`cdrop setup` (--allow-start). --cwd is then a path there (default: its home folder). --in (a multiplexer),\n" +
			"--session, --window, --pane, --command, --timeout (up to 10m), and agent arguments work as they do here,\n" +
			"and that machine's launch_in and launch_command fill in the ones you leave out. That machine shares the\n" +
			"agent, so it prints an ID you can read and message from here, --wait reads the reply through the org,\n" +
			"--name labels its tab there, and --share has nothing to add.\n\n" +
			"--in desktop, t3, or conductor starts claude or codex in an app instead of a multiplexer:\n" +
			"  desktop    the Codex desktop app: a new thread in --cwd that runs --prompt at once; --wait works\n" +
			"             the Claude desktop app: a new session in --cwd with --prompt filled into its composer\n" +
			"  conductor  a new Conductor workspace for the repository at --cwd, with --prompt filled in\n" +
			"  t3         a new T3 Code thread in --cwd, started with --prompt (required); --wait works, and\n" +
			"             arguments after -- go to `t3 thread start` (--model, --provider, --worktree, …)\n" +
			"The Claude desktop app and Conductor do not send a prompt by themselves, nor does Codex without\n" +
			"--prompt: send it in the app, and start waits (default 5m) for the session to appear and prints its ID.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind := strings.ToLower(args[0])
			var agentArgs []string
			if at := cmd.ArgsLenAtDash(); at >= 0 {
				if at != 1 {
					return fmt.Errorf("put agent arguments after --, e.g. cdrop start claude -- --model x")
				}
				agentArgs = args[1:]
			} else if len(args) > 1 {
				return fmt.Errorf("unexpected arguments %q; put agent arguments after --", args[1:])
			}
			var worktree *agents.WorktreeSpec
			for _, flag := range []string{"worktree-branch", "worktree-base", "worktree-detach"} {
				if cmd.Flags().Changed(flag) {
					if cmd.Flag(flag).Value.String() == "" {
						return fmt.Errorf("--%s cannot be empty", flag)
					}
					worktree = &tree
				}
			}
			if strings.HasPrefix(machine, pool.CloudPrefix) {
				return fmt.Errorf("omit --machine for a cloud agent")
			}
			if _, local := harnessNames[kind]; !local && machine == "" && pool.ValidMachineName(kind) {
				unsupported := fmt.Errorf("unsupported agent %q (want %s or a connected cloud provider)", kind, strings.Join(agents.Kinds, ", "))
				m, ok, err := joined()
				if err != nil {
					return err
				}
				if !ok {
					return unsupported
				}
				ext, ok, err := findExtension(cmd.Context(), pool.Client{Membership: m}, kind)
				if err != nil {
					return fmt.Errorf("%w; cloud provider discovery failed: %w", unsupported, err)
				}
				if !ok || !ext.Cloud {
					return unsupported
				}
				if !ext.Connected {
					return fmt.Errorf("connect %s in Connections first", ext.Title)
				}
				if share || trust || worktree != nil || dir != "" || in != "" || command != "" || at != (agents.Placement{}) || len(agentArgs) > 0 || cmd.Flags().Changed("timeout") {
					return fmt.Errorf("cloud starts take a name and prompt, not machine options")
				}
				// Cloud starts use the member identity, not a locally discovered agent.
				return startRemote(cmd, m, pool.StartRequest{Machine: pool.CloudPrefix + kind, Kind: kind, Name: name, Prompt: prompt}, wait, waitTimeout, asJSON)
			}
			if machine != "" {
				m, err := orgMembership()
				if err != nil {
					return err
				}
				if machine != m.Machine {
					// Only what is named here goes: that machine's own config picks the rest, not this one's.
					opts := pool.StartOptions{Worktree: worktree, In: strings.ToLower(in), Command: command, Session: at.Session, Window: at.Window, Pane: at.Pane, Args: agentArgs}
					if cmd.Flags().Changed("timeout") {
						// Set, even to zero (do not wait), it is this command's, not that machine's minute.
						opts.Timeout = &timeout
					}
					return startRemote(cmd, m, pool.StartRequest{
						Machine: machine, Kind: kind, Dir: dir, Name: name, Prompt: prompt, Trust: trust,
						Agent: callerAgent(cmd.Context()), StartOptions: opts,
					}, wait, waitTimeout, asJSON)
				}
			}
			abs, err := filepath.Abs(firstNonEmptyString(dir, "."))
			if err != nil {
				return err
			}
			if info, err := os.Stat(abs); err != nil || !info.IsDir() {
				return fmt.Errorf("--cwd %s is not a directory", abs)
			}
			named := in != ""
			cfg, err := config.LoadCLIConfig()
			if err != nil {
				return err
			}
			in = firstNonEmptyString(in, cfg.LaunchIn)
			command = firstNonEmptyString(command, cfg.LaunchCommandFor(kind))
			app := agents.LaunchApp(in)
			if app != "" && !named && !agents.AppStarts(kind) {
				// The apps start Claude Code and Codex only; any other agent opens in a multiplexer.
				app, in = "", ""
			}
			if app != "" {
				if worktree != nil {
					return fmt.Errorf("worktree flags require a multiplexer, not --in %s", app)
				}
				// An app has no tab to label: T3 Code and the Codex desktop app title the thread with a name
				// given, and the Claude desktop app and Conductor have nowhere to show one.
				return startInApp(cmd, agents.LaunchOptions{
					Kind: kind, Dir: abs, Name: name, Mux: app, At: at, Command: cmd.Flag("command").Value.String(), Args: agentArgs,
					Prompt: prompt, Timeout: timeout,
				}, cmd.Flags().Changed("timeout"), wait, waitTimeout, asJSON, share)
			}
			if !agents.Named(name) {
				return errNoName(kind)
			}
			// atLaunch: the prompt goes on the agent's command line, not to its session once it is up.
			atLaunch := agents.PromptAtLaunch(kind, agentArgs)
			res, err := agents.Launch(cmd.Context(), newEnv, allProviders(), agents.LaunchOptions{
				Kind: kind, Dir: abs, Worktree: worktree, Name: name, Mux: strings.ToLower(in), At: at, Command: command, Args: agentArgs,
				Prompt: prompt, Trust: trust, Timeout: timeout, StartedBy: callerStarter(cmd.Context()),
				OnScreen: func(screen string, at agents.Location) {
					fmt.Fprintf(cmd.ErrOrStderr(), "%s in %s pane %s is %s; still waiting up to %s\n", kind, at.Mux, at.Pane, screenAdvice(screen, trust), timeout)
				},
			})
			where := agents.Where(res.Mux, res.Location.Session, res.Pane) + res.Description()
			if err != nil {
				if res.Pane != "" {
					return fmt.Errorf("%w (opened %s)", err, where)
				}
				return err
			}
			if screen := strings.TrimPrefix(res.Status, "waiting_for_"); screen != res.Status {
				started := kind
				if res.Registered {
					started = res.Session.ID
				}
				msg := fmt.Sprintf("started %s in %s, but it is %s", started, where, screenAdvice(screen, trust))
				if prompt != "" && !atLaunch {
					return fmt.Errorf("%s; the prompt was not sent", msg)
				}
				if prompt != "" {
					// It is on the agent's command line, and goes once the screen is answered.
					msg += "; the prompt is sent once that is answered"
					if wait {
						// Nothing will answer it while the screen is up, so there is no reply to wait for.
						return fmt.Errorf("%s, so there is no reply to wait for yet", msg)
					}
				}
				fmt.Fprintln(cmd.ErrOrStderr(), msg)
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				return nil
			}
			if !res.Registered {
				msg := fmt.Sprintf("started %s in %s, but it has not appeared in `cdrop list` after %s", kind, where, timeout)
				if prompt == "" && agents.PromptAtLaunch(kind, agentArgs) {
					msg += "; " + harnessNames[kind] + " creates its session when it gets its first message, so pass --prompt, or type one in the pane"
				}
				if prompt != "" && !atLaunch {
					return fmt.Errorf("%s; the prompt was not sent", msg)
				}
				fmt.Fprintln(cmd.ErrOrStderr(), msg)
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				return nil
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "started %s in %s\n", res.Session.ID, where)
			if share {
				if err := shareStarted(cmd, res.Session.ID); err != nil {
					return err
				}
			}
			if prompt != "" && atLaunch && wait {
				// It got the prompt on its command line; wait for its reply.
				// A brand-new session has no earlier copy of the prompt.
				final, err := waitForPrompt(cmd, res.Session, prompt, time.Now().Add(-timeout), 0, waitTimeout)
				if err != nil {
					return err
				}
				res.Session = final
			}
			if prompt != "" && !atLaunch {
				final, err := sendPrompt(cmd, res.Session, prompt, wait, waitTimeout)
				if err != nil {
					return err
				}
				if final.ID != res.Session.ID {
					// A Pi session without the extension takes its file's ID once it gets a message.
					fmt.Fprintf(cmd.ErrOrStderr(), "%s is now %s\n", res.Session.ID, final.ID)
					res.Session = final
					if share {
						if err := shareStarted(cmd, final.ID); err != nil {
							return err
						}
					}
				}
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			fmt.Fprintln(cmd.OutOrStdout(), res.Session.ID)
			return nil
		},
	}
	cmd.Flags().StringVar(&tree.Branch, "worktree-branch", "", "start in a managed checkout of this branch (with --worktree-base, create the branch)")
	cmd.Flags().StringVar(&tree.Base, "worktree-base", "", "start the new worktree branch at this ref or commit")
	cmd.Flags().StringVar(&tree.Detach, "worktree-detach", "", "start in a managed checkout detached at this ref or commit")
	cmd.Flags().StringVar(&machine, "machine", "", "start it on this machine in the org, if that machine lets this one (setup --allow-start)")
	cmd.Flags().StringVar(&dir, "cwd", "", "directory to start the agent in (default: current directory)")
	cmd.Flags().StringVar(&name, "name", "", "required in a multiplexer: "+nameHelp+"; in an app, the T3 Code or Codex desktop thread's title")
	cmd.Flags().StringVar(&in, "in", "", "multiplexer (tmux, herdr, rex) or app (desktop, t3, conductor) to start the agent in")
	cmd.Flags().StringVar(&at.Session, "session", "", "open a new window in this session (herdr: a tab in this workspace); `cdrop machines sessions` lists them")
	cmd.Flags().StringVar(&at.Window, "window", "", "open a new pane split in this window (herdr: tab)")
	cmd.Flags().StringVar(&at.Pane, "pane", "", "open a new pane split beside this pane (rex: block)")
	cmd.Flags().BoolVar(&trust, "trust", false, "accept a folder-trust prompt by trusting the folder")
	cmd.Flags().StringVar(&command, "command", "", `command line that starts the agent, e.g. "wrapper {agent}"`)
	cmd.Flags().StringVar(&prompt, "prompt", "", "first message to send once the agent is up")
	cmd.Flags().BoolVar(&wait, "wait", false, "with --prompt, wait for the reply and print it")
	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "how long to wait for the agent to appear")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 30*time.Minute, "how long --wait waits for the reply")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the launch result as JSON")
	cmd.Flags().BoolVar(&share, "share", false, "add the agent to the org's network once it is up, as cdrop share does (--machine always does)")
	return cmd
}

// nameHelp says what a start's name is, in `cdrop start`'s help and its tool's.
const nameHelp = "a short Title Case name for the task, shown as the tab's label"

// errNoName refuses a start into a multiplexer that names no task: its tab would say nothing of what the
// agent does.
func errNoName(kind string) error {
	return fmt.Errorf("--name is required: %s, like `cdrop start %s --name \"Fix Login Redirect\"`", nameHelp, kind)
}

// startRemote starts an agent on another machine in the org. The options this command takes for a local
// start go with it, and that machine's own launch_in and launch_command fill in the ones not given. That
// machine shares the agent, so --share has nothing left to do, and --wait reads it through the org.
func startRemote(cmd *cobra.Command, m pool.Membership, req pool.StartRequest, wait bool, waitTimeout time.Duration, asJSON bool) error {
	if agents.LaunchApp(req.In) != "" {
		return fmt.Errorf("--in %s opens an app, which needs someone at %s; start it there, or in %s", req.In, req.Machine, strings.Join(agents.Multiplexers, ", "))
	}
	if !agents.Named(req.Name) {
		return errNoName(req.Kind)
	}
	if t := req.AppearWithin(); t < 0 || t > pool.MaxStartTimeout {
		return fmt.Errorf("--timeout with --machine is from 0 to at most %s", pool.MaxStartTimeout)
	}
	if req.Dir != "" && !strings.HasPrefix(req.Dir, "/") {
		return fmt.Errorf("--cwd must be an absolute path on %s", req.Machine)
	}
	asked := req.StartOptions.Names()
	res, err := (pool.Client{Membership: m}).Start(cmd.Context(), req)
	var perr *pool.Error
	if len(asked) > 0 && errors.As(err, &perr) && perr.Code == "unsupported" {
		// A daemon from before StartOptions refuses the call that carries them, and starts nothing.
		return fmt.Errorf("%s runs a cdrop that cannot start agents with %s: update cdrop on %s", req.Machine, optionWords(asked), req.Machine)
	}
	if req.Worktree != nil && errors.Is(err, pool.ErrUnsupported) {
		return fmt.Errorf("the org server cannot start an agent in a worktree; update the server")
	}
	if err != nil {
		return err
	}
	where := req.Machine
	if res.Mux != "" {
		where = req.Machine + " " + agents.Where(res.Mux, res.Session, res.Pane)
	}
	where += res.Description()
	switch {
	case res.ID == "":
		fmt.Fprintf(cmd.ErrOrStderr(), "started %s in %s, but it has not appeared yet (%s)\n", req.Kind, where, res.Status)
	case res.Status != agents.LaunchRegistered:
		fmt.Fprintf(cmd.ErrOrStderr(), "started %s in %s, but it is %s; someone at %s has to finish it\n", res.ID, where, res.Status, req.Machine)
	default:
		fmt.Fprintf(cmd.ErrOrStderr(), "started %s in %s\n", res.ID, where)
		if res.Sent {
			fmt.Fprintln(cmd.ErrOrStderr(), "sent the prompt")
		}
	}
	printResult := func() error {
		if asJSON {
			return writeJSON(cmd.OutOrStdout(), res)
		}
		if res.ID != "" {
			fmt.Fprintln(cmd.OutOrStdout(), res.ID)
		}
		return nil
	}
	started := firstNonEmptyString(res.ID, req.Kind+" on "+req.Machine)
	if missing := slices.DeleteFunc(asked, func(o string) bool { return slices.Contains(res.Applied, o) }); len(missing) > 0 {
		// An older org server (or an older machine behind it) dropped them: the agent runs, but not as asked.
		if err := printResult(); err != nil {
			return err
		}
		return fmt.Errorf("started %s, but without %s: the org server or %s runs an older cdrop that drops them; update cdrop on %s, and the server", started, optionWords(missing), req.Machine, req.Machine)
	}
	if req.Prompt != "" && !res.Sent {
		if err := printResult(); err != nil {
			return err
		}
		return fmt.Errorf("the prompt was not sent to %s", started)
	}
	if wait && req.Prompt != "" {
		switch {
		case res.ID == "":
			return fmt.Errorf("%s has not appeared on %s, so there is no reply to wait for", req.Kind, req.Machine)
		case res.Status != agents.LaunchRegistered:
			return fmt.Errorf("%s is %s, so there is no reply to wait for yet", res.ID, res.Status)
		}
		// Every path reads with the count of what the session held before the prompt, never from zero
		// alone: the machine counts it (res.Prior) right before it sends the prompt, fails the start if it
		// cannot, and says when it cannot tell (PriorUnknown, a prompt on the command line of an agent
		// whose session turned out to hold something from before the launch). A machine from before Prior takes no agent arguments, so its session is new,
		// holds none, and zero is right.
		if res.PriorUnknown {
			if err := printResult(); err != nil {
				return err
			}
			return fmt.Errorf("started %s, but its session could not be told from one its arguments resumed, so there is no telling its reply from an earlier one to the same words; read it with `cdrop read %s`", started, res.ID)
		}
		if err := orgWaitReply(cmd, pool.Client{Membership: m}, res.ID, req.Prompt, "", res.Prior, waitTimeout, cmd.ErrOrStderr()); err != nil {
			return err
		}
	}
	return printResult()
}

// optionWords names start's options as its flags: --in, --command, ..., and agent arguments for args.
func optionWords(names []string) string {
	words := make([]string, len(names))
	for i, n := range names {
		words[i] = "--" + n
		if n == "args" {
			words[i] = "agent arguments"
		}
	}
	return strings.Join(words, ", ")
}

// shareStarted puts a session start just made on the org's network.
func shareStarted(cmd *cobra.Command, id string) error {
	n, err := readNetwork()
	if err != nil {
		return fmt.Errorf("started %s, but did not share it: %w", id, err)
	}
	env, _, idx, err := discover(cmd.Context())
	if err != nil {
		return err
	}
	n.add(id)
	if s, err := idx.Resolve(id); err == nil {
		n.following(cmd.Context(), env, idx, s)
	}
	if err := n.save(idx); err != nil {
		return err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "shared %s with %s as %s/%s\n", id, n.member.Org, n.member.Machine, id)
	return nil
}

// startInApp starts a session in an app. T3 Code and, given a prompt, the Codex desktop app start it by
// themselves. The Claude desktop app and Conductor open with the prompt filled in, and the session exists
// once the person sends it there; an app that could not be made to start by itself falls back to that.
func startInApp(cmd *cobra.Command, opts agents.LaunchOptions, timeoutSet, wait bool, waitTimeout time.Duration, asJSON, share bool) error {
	app := opts.Mux
	if app == agents.MuxDesktop {
		app = agents.DesktopApp(opts.Kind)
	}
	label := agents.AppLabel(app)
	var res agents.LaunchResult
	var err error
	byHand := !agents.AppSendsPrompt(opts.Kind, opts.Mux, opts.Prompt)
	if !byHand {
		res, err = agents.LaunchInApp(cmd.Context(), newEnv, allProviders(), opts)
		if errors.Is(err, agents.ErrAppCannotSend) && opts.Mux == agents.MuxDesktop {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s could not be started without you: %v\n", label, err)
			byHand = true
		}
	}
	if byHand {
		if wait {
			// The prompt can be edited in the app before it is sent, so there is no
			// known message to wait for a reply to.
			return fmt.Errorf("--wait does not work when the prompt is sent by hand in %s; use `cdrop read` once it starts", label)
		}
		if !timeoutSet {
			opts.Timeout = 5 * time.Minute
		}
		if agents.AppStarts(opts.Kind) {
			action := "send the first message there"
			switch {
			case opts.Mux == agents.AppConductor && opts.Prompt != "":
				action = "the prompt is filled in; check the repository and agent it shows, then create the workspace there"
			case opts.Mux == agents.AppConductor:
				action = "check the repository and agent it shows, then send the first message there"
			case opts.Prompt != "":
				action = "the prompt is filled in; press Enter there"
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "opening %s; %s to start it (waiting up to %s)\n", label, action, opts.Timeout)
		}
		opts.ByHand = true
		res, err = agents.LaunchInApp(cmd.Context(), newEnv, allProviders(), opts)
	}
	if err != nil {
		return err
	}
	if !res.Registered {
		if byHand {
			fmt.Fprintf(cmd.ErrOrStderr(), "no new %s session in %s appeared after %s; it starts when its first message is sent\n", opts.Kind, label, opts.Timeout)
		}
		if asJSON {
			if err := writeJSON(cmd.OutOrStdout(), res); err != nil {
				return err
			}
		}
		if !byHand && opts.Timeout > 0 {
			// The app has the prompt, but there is no session to name, wait on, or message.
			return fmt.Errorf("started %s thread %s, but its %s session has not appeared in `cdrop list` after %s; look for it in %s, and in `cdrop list` once its agent runs",
				label, res.Pane, opts.Kind, opts.Timeout, label)
		}
		return nil
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "started %s in %s\n", res.Session.ID, label)
	if share {
		if err := shareStarted(cmd, res.Session.ID); err != nil {
			return err
		}
	}
	if wait {
		// The app sent the prompt as the thread's first message; a new thread has no earlier copy of it.
		final, err := waitForPrompt(cmd, res.Session, opts.Prompt, time.Now().Add(-opts.Timeout), 0, waitTimeout)
		if err != nil {
			return err
		}
		res.Session = final
	}
	if asJSON {
		return writeJSON(cmd.OutOrStdout(), res)
	}
	fmt.Fprintln(cmd.OutOrStdout(), res.Session.ID)
	return nil
}

// sendPrompt delivers the first message to a freshly started session.
// It returns the session as it is afterwards, whose ID may have changed.
func sendPrompt(cmd *cobra.Command, s agents.Session, prompt string, wait bool, waitTimeout time.Duration) (agents.Session, error) {
	env, providers, idx, err := discover(cmd.Context())
	if err != nil {
		return s, err
	}
	target, err := idx.Resolve(s.ID)
	if err != nil {
		return s, err
	}
	sentAt := time.Now()
	since := sentAt.Add(-5 * time.Second)
	prior := 0
	if wait {
		prior = priorMatches(cmd.Context(), env, providers, idx, target, prompt, since)
	}
	got, err := agents.Send(cmd.Context(), env, providers, idx, target, prompt, agents.SendOptions{})
	if err != nil {
		return s, fmt.Errorf("started %s but sending the prompt failed: %w", s.ID, err)
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "sent the prompt via %s\n", got.Delivery)
	if !wait {
		// The first message can change a Pi session's ID; report the one that stays live.
		return agents.Settle(cmd.Context(), newEnv, providers, got, 30*time.Second, 0), nil
	}
	return waitForPrompt(cmd, got, prompt, since, prior, waitTimeout)
}

// waitForPrompt waits for the reply to prompt in s and prints it.
// prior is the number of messages that already looked like prompt before it was sent.
func waitForPrompt(cmd *cobra.Command, s agents.Session, prompt string, since time.Time, prior int, waitTimeout time.Duration) (agents.Session, error) {
	ctx, cancel := context.WithTimeout(cmd.Context(), waitTimeout)
	defer cancel()
	msgs, final, err := agents.WaitForReply(ctx, newEnv, allProviders(), s, agents.WaitOptions{Timeout: waitTimeout, Sent: prompt, Since: since, PriorMatches: prior})
	if err != nil {
		return s, err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "%s is %s\n", final.ID, final.Status)
	printEntries(cmd.ErrOrStderr(), pool.FromMessages(msgs))
	return final, nil
}

// screenAdvice says what a first-run screen is waiting for and how to get past it.
func screenAdvice(screen string, trust bool) string {
	if screen == agents.ScreenTrust {
		if trust {
			return "waiting at a folder-trust prompt that --trust could not answer; answer it in the pane"
		}
		return "waiting at a folder-trust prompt; answer it in the pane, or pass --trust"
	}
	return "waiting at a first-run " + screen + " screen (such as login); finish it in the pane"
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
