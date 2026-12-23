package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/clikit"
	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/localhome"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/update"
	"github.com/spf13/cobra"
)

// Setting a machine up is one flow, whoever runs it: get into an org, run the daemon, and give the
// agent harnesses the CLI skill. At a terminal it is pages that ask (onboard_tui.go); anywhere
// else, and with --yes, every answer is a flag and nothing waits for a key. `setup` runs all of it;
// `join`, `init`, and `setup agents` are the same flow with part of it already answered.

// How a machine gets into an org.
const (
	howBrowser = "browser" // a person approves it on the console
	howInvite  = "invite"  // with an invite another machine made
	howNewOrg  = "new"     // by starting an org
)

// machineFlags are every choice setup takes as a flag.
type machineFlags struct {
	server, name       string
	share              shareFlags
	noDaemon, noAgents bool
	agents             agentChoices
	asJSON             bool
	// How to get into an org. Only setup takes these as flags; join and init take them as arguments.
	join                       bool
	invite, newOrg, adminToken string
	// org is the org to join over a tailnet, when the device can join several.
	org string
	// mustJoin is set by join and init, which refuse a machine that is already in an org; lenient that
	// they leave the agent harnesses alone, and say so, when nobody agreed to changing them.
	mustJoin, lenient bool
	// agentsOnly is `setup agents`: only the harnesses.
	agentsOnly bool
	local      bool // harness-only setup for an unjoined machine; disable uploads
}

func (f *machineFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.server, "server", pool.DefaultServer, "the Context Drop server")
	cmd.Flags().StringVar(&f.name, "name", "", "this machine's name in the org (default: from the hostname)")
	f.share.register(cmd)
	cmd.Flags().StringArrayVar(&f.share.dirs, "share", nil, "share every agent working in this directory or below it (repeatable)")
	cmd.Flags().BoolVar(&f.share.none, "share-none", false, "share only the agents you add with cdrop share (the default on a new machine)")
	cmd.Flags().BoolVar(&f.noDaemon, "no-daemon", false, "don't install the daemon service")
	cmd.Flags().BoolVar(&f.noAgents, "no-agents", false, "don't change agent harnesses (the same as --agents none)")
	f.agents.register(cmd)
	cmd.Flags().BoolVar(&f.asJSON, "json", false, "print what happens as JSON, one object a line: the approval link as soon as there is one, then the result")
	cmd.Flags().StringVar(&f.org, "org", "", "on a server in your tailnet, the org to join when you can join several")
}

func (f *machineFlags) check(cmd *cobra.Command) error {
	if f.local {
		for _, name := range []string{"join", "invite", "new-org", "admin-token", "server", "org", "name", "share", "share-all", "share-none", "accept", "read-only", "allow-start"} {
			if cmd.Flags().Changed(name) {
				return fmt.Errorf("--local cannot be combined with --%s", name)
			}
		}
		f.agentsOnly, f.noDaemon = true, true
	}
	if err := f.share.check(); err != nil {
		return err
	}
	if err := f.agents.check(); err != nil {
		return err
	}
	ways := 0
	for _, set := range []bool{f.join, f.invite != "", f.newOrg != ""} {
		if set {
			ways++
		}
	}
	if ways > 1 {
		return fmt.Errorf("use one of --join, --invite, and --new-org")
	}
	if f.org != "" && (f.invite != "" || f.newOrg != "") {
		return fmt.Errorf("--org names the org to join over a tailnet; an invite names its own, and --new-org starts one")
	}
	if f.name != "" && !pool.ValidMachineName(f.name) {
		return fmt.Errorf("--name %q: use lowercase letters, digits, and dashes", f.name)
	}
	if f.newOrg != "" && !pool.ValidMachineName(f.newOrg) {
		return fmt.Errorf("org name %q: use lowercase letters, digits, and dashes", f.newOrg)
	}
	return nil
}

// machineState is what is set up on this machine now.
type machineState struct {
	member pool.Membership
	joined bool
	// service reports whether a daemon service is installed, installed the choices it runs with, and
	// args its arguments as the service file has them.
	service   bool
	installed shareFlags
	args      []string
	// exe is the binary the service runs.
	exe string
	// share is what the machine shares now: the service's flags, with the shared folders (folders,
	// kept in shared.json).
	share   shareFlags
	folders []string
	// steps are the changes the installed harnesses can be given.
	steps []harnessStep
}

func readMachineState(f *machineFlags) (machineState, error) {
	var st machineState
	var err error
	if st.member, st.joined, err = joined(); err != nil {
		return st, err
	}
	if st.joined && (f.local || f.mustJoin || f.join || f.invite != "" || f.newOrg != "") {
		return st, fmt.Errorf("this machine is already in org %s as %s; run `cdrop leave` first", st.member.Org, st.member.Machine)
	}
	st.installed, st.service = installedShare()
	if f.local && st.service {
		return st, fmt.Errorf("an org service is installed; remove it before local setup")
	}
	st.args, _, _ = serviceArgs()
	if argv, _, err := serviceArgv(); err == nil && len(argv) > 0 {
		st.exe = argv[0]
	}
	st.share = st.installed
	if st.joined {
		if home, err := localhome.Root(); err == nil {
			shared, _ := pool.LoadFolders(home)
			for _, f := range shared {
				st.folders = append(st.folders, f.Path)
			}
			st.share.dirs = slices.Clone(st.folders)
		}
	}
	st.share.none = !st.share.all && len(st.share.dirs) == 0
	if f.noAgents && (f.noDaemon || st.service) {
		return st, nil
	}
	// The harnesses and the service both run this binary, so it has to be one that stays.
	exe, err := daemonExe()
	if err != nil {
		return st, err
	}
	if !f.noAgents {
		st.steps, err = harnessSteps(exe)
	}
	return st, err
}

// setupPlan is everything setup has decided: flags, answers, and the defaults for the rest.
type setupPlan struct {
	flags machineFlags
	state machineState
	// how is one of the how* constants, or "" for a machine that is already in an org or was not told.
	how                             string
	server, invite, org, name       string
	share                           shareFlags
	acceptFromFlags, shareFromFlags bool
	allowStartFromFlags             bool
	// kinds are the harnesses to change; tools, reply, briefing, and deliver what to give them.
	kinds                           map[string]bool
	tools, reply, briefing, deliver bool
	// launchIn is where `start` opens new agents (launch_in), as the launch page left it; launchWas
	// is what the config says now.
	launchIn, launchWas string
	// connected is set when this run put the machine in its org.
	connected bool
	result    setupResult
	// tailnet is who a server in a tailnet sees this device as, when the server is in one; found is set
	// when setup found that server on the tailnet itself. joinOrg is the org to join there.
	tailnet *pool.TailnetWho
	found   bool
	joinOrg string
}

func newSetupPlan(cmd *cobra.Command, f *machineFlags, st machineState) (*setupPlan, error) {
	p := &setupPlan{flags: *f, state: st, server: strings.TrimRight(f.server, "/"), invite: strings.TrimSpace(f.invite), org: strings.TrimSpace(f.newOrg), name: f.name, joinOrg: f.org}
	switch {
	case f.join:
		p.how = howBrowser
	case f.invite != "":
		p.how = howInvite
	case f.newOrg != "":
		p.how = howNewOrg
	}
	if p.name == "" {
		host, err := os.Hostname()
		if err != nil {
			return nil, err
		}
		p.name = pool.MachineName(host)
	}
	// What to share: what the flags say, else what the installed daemon shares, else only added agents.
	acceptGiven := cmd.Flags().Changed("accept") || cmd.Flags().Changed("read-only")
	p.share = shareFlags{none: true, accept: f.share.acceptance()}
	p.acceptFromFlags = acceptGiven
	if st.service {
		p.share = st.share
		if acceptGiven {
			p.share.accept = f.share.acceptance()
		}
	} else if len(st.folders) > 0 {
		// Folders shared by hand need no service to be kept, so they are there before one is installed.
		p.share.dirs, p.share.none = st.share.dirs, false
	}
	// Who may start agents here stays as it is, and nobody on a new machine, unless --allow-start says.
	if cmd.Flags().Changed("allow-start") {
		p.allowStartFromFlags = true
		p.share.allowStart = f.share.starters()
	}
	if f.share.set() {
		p.shareFromFlags = true
		p.share.dirs, p.share.all, p.share.none = f.share.dirs, f.share.all, f.share.none
	}
	p.kinds = map[string]bool{}
	if !f.noAgents && !slices.Contains(f.agents.only, "none") {
		for _, k := range installedKinds(st.steps) {
			p.kinds[k] = f.agents.wants(k)
		}
	}
	p.tools, p.reply, p.briefing, p.deliver = f.agents.mcp, !f.agents.noReply, f.agents.briefing, p.deliverDefault()
	if cfg, err := config.LoadCLIConfigFile(); err == nil {
		p.launchIn, p.launchWas = cfg.LaunchIn, cfg.LaunchIn
	}
	return p, nil
}

// takesMessages reports whether this machine's agents take messages from anyone.
func (p *setupPlan) takesMessages() bool { return p.share.acceptance() != pool.AcceptNone }

// deliverDefault is whether Claude Code is set to take messages without asking when nobody says: yes on
// a machine that takes messages, which is what the setting is for, and never with --no-deliver.
func (p *setupPlan) deliverDefault() bool { return !p.flags.agents.noDeliver && p.takesMessages() }

// daemonArgs are the arguments the daemon should run with, and whether the service has to be
// (re)installed to make it so.
func (p *setupPlan) daemonArgs() (args []string, change bool, err error) {
	if p.flags.noDaemon || p.flags.agentsOnly {
		return nil, false, nil
	}
	// The folders are checked here and kept in shared.json (sharedFolders), where the daemon reads them
	// on every scan: its flags say only whether it shares every agent, and whose messages it takes.
	// A machine that shares every agent may have folders in the file too, which do nothing while it does:
	// only flags that ask for both are refused. A folder that is shared already is not looked for again,
	// so one that has since been deleted does not stop setup.
	flags := p.share
	if flags.all && !p.shareFromFlags {
		flags.dirs = nil
	}
	if err = flags.check(); err != nil {
		return nil, false, err
	}
	for _, d := range flags.dirs {
		if slices.Contains(p.state.share.dirs, absFolder(d)) {
			continue
		}
		if _, err = expandDir(d); err != nil {
			return nil, false, err
		}
	}
	flags.dirs = nil
	if args, err = flags.daemonArgs(); err != nil {
		return nil, false, err
	}
	if !p.state.service {
		return args, true, nil
	}
	// The arguments the service file has, not the choices read back from them: one written by an older
	// version, with a flag the daemon no longer takes, is written again.
	return args, !slices.Equal(args, p.state.args) || p.state.runsLegacyName(), nil
}

// runsLegacyName reports whether the service runs this binary by its name from before cdrop, through
// the context-drop link left beside it, as a service installed then does until setup writes it again.
// A context-drop that is some other binary is not this one's to replace.
func (st machineState) runsLegacyName() bool {
	if filepath.Base(st.exe) != update.LegacyName {
		return false
	}
	exe, err := daemonExe()
	return err == nil && filepath.Base(exe) == "cdrop" && sameFile(st.exe, exe)
}

// sharedFolders are the folders the machine should share, as absolute paths, and whether that is a
// change to what shared.json holds.
func (p *setupPlan) sharedFolders() (dirs []string, change bool) {
	if p.flags.noDaemon || p.flags.agentsOnly {
		return nil, false
	}
	if p.share.all {
		// Every agent is shared whatever the folders are, so they stay as they are.
		return p.state.folders, false
	}
	for _, d := range p.share.dirs {
		if abs := absFolder(d); !slices.Contains(dirs, abs) {
			dirs = append(dirs, abs)
		}
	}
	return dirs, !slices.Equal(dirs, p.state.folders)
}

// harnessTodo are the harness changes the plan makes: those chosen that are not in place.
func (p *setupPlan) harnessTodo() []harnessStep {
	// A harness has Context Drop's tools after this run if they are in place, or the plan adds them.
	tools := map[string]bool{}
	for _, s := range p.state.steps {
		if s.Part == partTools {
			tools[s.Kind] = tools[s.Kind] || s.Done || p.tools
		}
	}
	var todo []harnessStep
	for _, s := range p.state.steps {
		localDelivery := s.localDelivery && p.flags.local && !p.flags.agents.noMCP
		wanted := s.Part == partSkill || localDelivery || (s.Part == partTools && p.tools) || (s.Part == partReply && p.reply) || (s.Part == partBriefing && p.briefing) || (s.Part == partDeliver && p.deliver)
		if s.needsTools && !tools[s.Kind] {
			wanted = false // nothing to change until the tools are there
		}
		if p.kinds[s.Kind] && wanted && !s.Done {
			todo = append(todo, s)
		}
	}
	return todo
}

// setupResult is what setup did, as --json prints it.
type setupResult struct {
	Event   string `json:"event"` // "done"
	Local   bool   `json:"local,omitempty"`
	Org     string `json:"org,omitempty"`
	Machine string `json:"machine,omitempty"`
	Server  string `json:"server,omitempty"`
	// Joined is set when this run put the machine in the org.
	Joined bool          `json:"joined"`
	Daemon *daemonResult `json:"daemon,omitempty"`
	// Agents are the harness changes made, or already in place.
	Agents []agentResult `json:"agents"`
	// Failed says what did not get set up; empty when everything did.
	Failed []string `json:"failed,omitempty"`
}

type daemonResult struct {
	// Installed is set when the daemon runs as a background service after this run.
	Installed bool `json:"installed"`
	// Sharing is "added" (only agents added with `cdrop share`), "folders", or "all".
	Sharing string   `json:"sharing"`
	Folders []string `json:"folders,omitempty"`
	Accept  string   `json:"accept"`
	// AllowStart is who may start agents here (see `daemon --allow-start`); empty is nobody.
	AllowStart []string `json:"allow_start,omitempty"`
	Logs       string   `json:"logs,omitempty"`
	// Run is the command to keep running by hand where there is no service manager.
	Run string `json:"run,omitempty"`
}

type agentResult struct {
	Harness string `json:"harness"`
	Change  string `json:"change"`
	// Status is "added", "already", or "failed".
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// connect puts this machine in its org the way the plan says and saves the membership. approval is
// called with the link and code once a person has to approve the machine in a browser.
func (p *setupPlan) connect(ctx context.Context, approval func(pool.DeviceStart, bool)) error {
	var m pool.Membership
	var err error
	switch p.how {
	case howInvite:
		m, err = pool.Join(ctx, nil, p.server, p.invite, p.name)
	case howNewOrg:
		m, err = pool.Signup(ctx, nil, p.server, p.org, p.name, firstNonEmptyString(p.flags.adminToken, getenv("CONTEXT_DROP_ADMIN_TOKEN")))
	case howTailnet:
		m, err = p.joinTailnet(ctx)
	default:
		m, err = joinInBrowser(ctx, p.server, p.name, approval)
	}
	if err != nil {
		return err
	}
	root, err := localhome.Ensure()
	if err != nil {
		return err
	}
	if err := pool.SaveMembership(root, m); err != nil {
		return err
	}
	p.state.member, p.state.joined, p.connected = m, true, true
	return nil
}

func (p *setupPlan) joinedLine() string {
	m := p.state.member
	if p.how == howNewOrg {
		return fmt.Sprintf("Started org %s with this machine as %s", m.Org, m.Machine)
	}
	return fmt.Sprintf("Joined %s as %s", m.Org, m.Machine)
}

// setupChange is one change setup made to this machine, or failed to (Err).
type setupChange struct {
	// Kind is the harness it changed, or "" for the daemon; Part which of a harness's parts.
	Kind string
	Part harnessPart
	Text string
	Err  error
}

func (c setupChange) line() string {
	if c.Err != nil {
		return "✗ " + c.Text + ": " + oneLine(c.Err)
	}
	return "✓ " + c.Text
}

// apply makes the plan's changes to this machine: the daemon's service, then each harness. It reports
// each one as it is made, and keeps going past a failure.
func (p *setupPlan) apply(report func(setupChange)) {
	m := p.state.member
	p.result = setupResult{Event: "done", Local: p.flags.local, Org: m.Org, Machine: m.Machine, Server: m.Server, Joined: p.connected, Agents: []agentResult{}}
	fail := func(c setupChange) {
		p.result.Failed = append(p.result.Failed, c.Text)
		report(c)
	}
	if args, change, err := p.daemonArgs(); err != nil {
		fail(setupChange{Text: "the daemon", Err: err})
	} else if !p.flags.noDaemon && !p.flags.agentsOnly {
		d := &daemonResult{Installed: p.state.service, Sharing: "added", Accept: p.share.acceptance(), AllowStart: p.share.starters()}
		switch {
		case p.share.all:
			d.Sharing = "all"
		case len(p.share.dirs) > 0:
			d.Sharing = "folders"
			for _, dir := range p.share.dirs {
				d.Folders = append(d.Folders, absFolder(dir)) // daemonArgs checked them
			}
		}
		p.result.Daemon = d
		folders, foldersChange := p.sharedFolders()
		if foldersChange {
			home, err := localhome.Ensure()
			if err == nil {
				err = pool.SetFolders(home, folders, time.Now())
			}
			switch {
			case err != nil:
				fail(setupChange{Text: "the shared folders", Err: err})
			case !change:
				report(setupChange{Text: "Sharing " + p.share.sharing()})
			}
		}
		if change {
			logs, err := installService(args)
			switch {
			case errors.Is(err, errNoServiceManager):
				d.Run = strings.TrimSpace("cdrop daemon " + strings.Join(args, " "))
				report(setupChange{Text: "There is no launchd or systemd here: keep `" + d.Run + "` running yourself"})
			case err != nil:
				fail(setupChange{Text: "the daemon", Err: err})
			default:
				d.Installed, d.Logs = true, logs
				report(setupChange{Text: "Daemon running, " + p.share.describe()})
			}
		}
	}
	for _, s := range p.state.steps {
		if s.Done && p.kinds[s.Kind] {
			p.result.Agents = append(p.result.Agents, agentResult{Harness: s.Kind, Change: s.What, Status: "already"})
		}
	}
	for _, s := range p.harnessTodo() {
		r := agentResult{Harness: s.Kind, Change: s.What, Status: "added"}
		c := setupChange{Kind: s.Kind, Part: s.Part, Text: harnessNames[s.Kind] + ": " + s.What}
		if c.Err = s.apply(); c.Err != nil {
			r.Status, r.Error = "failed", oneLine(c.Err)
			fail(c)
		} else {
			report(c)
		}
		p.result.Agents = append(p.result.Agents, r)
	}
	// Setup ran: `cdrop` alone stops offering it. A config file that cannot be read is not written over,
	// since it may hold settings; setup says what is wrong with it.
	cfg, err := config.LoadCLIConfigFile()
	if err != nil {
		fail(setupChange{Text: "saving setup to ~/.context-drop/config.toml", Err: err})
		return
	}
	local := p.flags.local || (cfg.LocalOnly && !p.state.joined)
	if !cfg.SetupDone || p.launchChange() || cfg.LocalOnly != local {
		cfg.LocalOnly = local
		cfg.SetupDone = true
		if p.launchChange() {
			cfg.LaunchIn = p.launchIn
		}
		if err := config.SaveCLIConfig(cfg); err != nil {
			fail(setupChange{Text: "saving setup to ~/.context-drop/config.toml", Err: err})
		} else if p.launchChange() {
			report(setupChange{Text: "New agents open: " + launchLabel(p.launchIn)})
		}
	}
}

// launchChange reports whether setup is to change where `start` opens new agents.
func (p *setupPlan) launchChange() bool { return p.launchIn != p.launchWas }

// launchLabel names a launch_in value as the launch page shows it.
func launchLabel(in string) string {
	labels, values, _ := launchChoices()
	if i := slices.Index(values, in); i >= 0 {
		return labels[i]
	}
	return in
}

func (p *setupPlan) failed() error {
	if len(p.result.Failed) == 0 {
		return nil
	}
	what := strings.Join(p.result.Failed, " and ") + " failed to set up (see above)"
	if p.state.joined && !p.flags.agentsOnly {
		return fmt.Errorf("this machine is in org %s, but %s", p.state.member.Org, what)
	}
	return errors.New(what)
}

func oneLine(err error) string {
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 300 {
		s = s[:299] + "…"
	}
	return s
}

// runMachineSetup is setup, for whoever runs it: pages at a terminal, lines and flags anywhere else.
func runMachineSetup(cmd *cobra.Command, f *machineFlags) error {
	if err := f.check(cmd); err != nil {
		return err
	}
	st, err := readMachineState(f)
	if err != nil {
		return err
	}
	p, err := newSetupPlan(cmd, f, st)
	if err != nil {
		return err
	}
	p.probeTailnet(cmd.Context(), cmd.Flags().Changed("server"))
	if hasTerminal(cmd) && !f.agents.yes && !f.asJSON {
		return runSetupPages(cmd, p)
	}
	return runSetupLines(cmd, p)
}

const sessionHint = "Try your running sessions first. Restart a session only if it needs to load a new integration."

// runSetupLines is setup with nobody to ask: it never waits for a key. What it was not told and cannot
// default stops it before anything changes, with the command that says it.
func runSetupLines(cmd *cobra.Command, p *setupPlan) error {
	f := &p.flags
	out := cmd.OutOrStdout()
	if f.asJSON {
		out = cmd.ErrOrStderr()
	}
	emit := func(v any) {
		if f.asJSON {
			_ = json.NewEncoder(cmd.OutOrStdout()).Encode(v)
		}
	}
	if p.found {
		fmt.Fprintln(out, p.foundLine())
	}
	if p.tailnet != nil && p.how == "" {
		p.how = howTailnet
	}
	if p.how == howTailnet {
		if err := p.pickTailnetOrg(); err != nil {
			return err
		}
	}
	if !f.agentsOnly && !p.state.joined && p.how == "" {
		return fmt.Errorf("this machine is not in an org yet, and setup has no terminal to ask how it gets into one. "+
			"For this device only, run `cdrop setup --local --yes`. With --join it waits while a person approves this machine in their browser, and prints the link and the code to give them; "+
			"with an invite from `cdrop invite`, use --invite cdi_… instead, and to start a new org, --new-org NAME. Run:\n\n  %s", p.command(true))
	}
	// Changing a person's harness config takes their say-so: --yes, or naming the harnesses.
	todo := p.harnessTodo()
	if agreed := f.agents.yes || len(f.agents.only) > 0; !agreed && len(todo) > 0 {
		if !f.lenient {
			var lines []string
			for _, s := range todo {
				lines = append(lines, "  - "+harnessNames[s.Kind]+": "+s.What)
			}
			return fmt.Errorf("setup would change these agent harnesses, and has no terminal to ask first:\n%s\n\n"+
				"--agents claude,codex names the harnesses to change, --no-mcp, --no-reply, --no-briefing, and --no-deliver leave a part out, and --no-agents changes none. "+
				"To make the changes above, run:\n\n  %s", strings.Join(lines, "\n"), p.command(false))
		}
		p.kinds = map[string]bool{}
		defer fmt.Fprintf(out, "To install the cdrop skill, run `cdrop setup agents`.\n")
	}
	if _, _, err := p.daemonArgs(); err != nil {
		return err
	}
	if !f.agentsOnly && !p.state.joined {
		err := p.connect(cmd.Context(), func(req pool.DeviceStart, opened bool) {
			emit(map[string]any{"event": "approval", "url": req.URL, "code": req.Code, "expires_in_seconds": int(approvalWait.Seconds())})
			fmt.Fprintf(out, "To approve this machine, open %s and check that the page shows the code %s. If you are an agent, give your person that link and code. Waiting up to 10 minutes.\n", req.URL, req.Code)
		})
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "✓ "+p.joinedLine())
	}
	changed := 0
	p.apply(func(c setupChange) {
		changed++
		fmt.Fprintln(out, c.line())
	})
	emit(p.result)
	if err := p.failed(); err != nil {
		return err
	}
	if changed == 0 && !p.connected {
		fmt.Fprintln(out, "✓ Nothing to change: this machine is set up.")
	}
	if len(todo) > 0 && len(p.kinds) > 0 {
		fmt.Fprintln(out, sessionHint)
	}
	if f.local || p.connected || changed > 0 {
		for _, line := range p.afterLines() {
			fmt.Fprintln(out, line)
		}
	}
	return nil
}

// afterLines say what to do next, once a machine is set up.
func (p *setupPlan) afterLines() []string {
	if p.flags.local {
		return []string{"Local only: no org, daemon, sharing or uploads.", `Run cdrop list --all, then cdrop read ID or cdrop send ID "hello".`}
	}
	if p.flags.agentsOnly || !p.state.joined {
		return nil
	}
	var lines []string
	if !p.share.all && !p.flags.noDaemon {
		lines = append(lines, "No agent is on the org's network until you add it: run `cdrop share` to pick some, or `cdrop share self` from inside an agent.")
	}
	if p.flags.noDaemon {
		lines = append(lines, "The daemon is not installed; run `cdrop setup` to keep this machine connected.")
	}
	return append(lines, "Try `cdrop list`, then `cdrop send TARGET \"hello\"`.")
}

// command is the setup command that says what this run was told, and yes: what to run instead. join
// adds joining an org by approval, for a run that was not told how.
func (p *setupPlan) command(join bool) string {
	f := &p.flags
	words := []string{"cdrop", "setup"}
	if f.local {
		words = append(words, "--local")
	} else if f.agentsOnly {
		words = append(words, "agents")
	}
	add := func(set bool, flag ...string) {
		if set {
			words = append(words, flag...)
		}
	}
	add(f.join || join, "--join")
	add(f.invite != "", "--invite", f.invite)
	add(f.newOrg != "", "--new-org", f.newOrg)
	add(f.org != "", "--org", f.org)
	add(f.server != pool.DefaultServer && !f.agentsOnly, "--server", f.server)
	add(f.name != "", "--name", f.name)
	add(f.share.all, "--share-all")
	for _, d := range f.share.dirs {
		add(true, "--share", d)
	}
	add(f.share.none, "--share-none")
	add(f.share.acceptance() != pool.AcceptOrg, "--accept", f.share.acceptance())
	add(p.allowStartFromFlags, "--allow-start="+firstNonEmptyString(strings.Join(f.share.starters(), ","), pool.StartNobody))
	add(len(f.agents.only) > 0, "--agents", strings.Join(f.agents.only, ","))
	add(f.agents.mcp, "--mcp")
	add(f.agents.briefing, "--briefing")
	add(f.agents.noMCP, "--no-mcp")
	add(f.agents.noReply, "--no-reply")
	add(f.agents.noBrief, "--no-briefing")
	add(f.agents.noDeliver, "--no-deliver")
	add(f.noAgents, "--no-agents")
	add(f.noDaemon && !f.agentsOnly, "--no-daemon")
	add(f.asJSON, "--json")
	return strings.Join(append(words, "--yes"), " ")
}

const setupLong = "For this device only, run `cdrop setup --local`. No account, server, sharing or daemon.\n" +
	"Installs the CLI skill, permissions and Pi messaging extension. MCP and briefings stay optional.\n" +
	"Local setup disables uploads and refuses machines already in an org.\n\n" +
	"Without --local, setup does three things:\n\n" +
	"  1. Puts the machine in an org: a person approves it in their browser (--join), or it uses an invite\n" +
	"     (--invite cdi_…, from `cdrop invite` on a machine in the org), or it starts an org (--new-org NAME).\n" +
	"  2. Runs the daemon in the background from login on, which keeps the machine connected. A connected\n" +
	"     machine shares no agents: the org reaches only the ones you add with `cdrop share`.\n" +
	"     --share DIR (repeatable) also shares every agent working under DIR, and --share-all every agent.\n" +
	"     --accept says who may message shared agents: org (the default), mine, or none. --allow-start\n" +
	"     says who may start new agents here with `cdrop start --machine`: org, mine, machine names, or\n" +
	"     people's IDs. Nobody may by default. They choose the command line that starts the agent too\n" +
	"     (start --command), so it is any program run as you, and may stop the agents this machine shares\n" +
	"     (`cdrop stop`).\n" +
	"  3. Gives the agent harnesses installed here (Claude Code, Codex, OpenCode, Pi, Muse Code, Antigravity)\n" +
	"     the cdrop CLI skill and allows Context Drop commands and tools without approval prompts.\n" +
	"     MCP (--mcp) and session-start briefings (--briefing) are separate opt-ins, even with --yes.\n" +
	"     On a machine that takes messages it also sets Claude Code to take them without asking, so they\n" +
	"     reach sessions that run commands without asking; `setup agents --help` says what that lets in.\n\n" +
	"At a terminal, setup is a page for each of these, and nothing but joining the org changes until you confirm\n" +
	"on the last one. On a machine that is set up, it opens on what is chosen now and changes only what you change.\n\n" +
	"For agents and scripts: with no terminal, or with --yes, setup never asks. One command does it all:\n\n" +
	"  cdrop setup --join --yes\n\n" +
	"On a server in your tailnet (found by itself when --server is not given) it joins as this device, with no\n" +
	"link or code; --org names the org when the device can join several.\n\n" +
	"Elsewhere it prints `To approve this machine, open URL … code ABCD-EFGH`: give your person that link and code,\n" +
	"and keep the command running; it goes on by itself when they approve, and gives up after 10 minutes. Every\n" +
	"line it prints after that starts with ✓ for a change made or ✗ for one that failed, and it exits non-zero\n" +
	"if any failed. --json prints one JSON object a line instead: {\"event\":\"approval\",\"url\":…,\"code\":…} as soon\n" +
	"as there is a link, then {\"event\":\"done\",\"org\":…,\"machine\":…,\"daemon\":{…},\"agents\":[…]}. When setup is not\n" +
	"told something it needs, it changes nothing, exits non-zero, and prints the command to run instead.\n" +
	"--agents claude,codex limits the harnesses changed (all, none), --no-mcp, --no-reply, --no-briefing, and\n" +
	"--no-deliver leave a part out, and --no-daemon and --no-agents skip a whole step. Running it again changes\n" +
	"only what is missing.\n\n" +
	"Then add agents to the org: `cdrop share` (from inside an agent, `cdrop share self`)."

func newInitCommand() *cobra.Command {
	f := machineFlags{mustJoin: true, lenient: true}
	cmd := &cobra.Command{
		Use: "init ORG",
		// `setup --new-org ORG` is the same thing, and the one people are pointed to.
		Hidden: true,
		Short:  "Start an org with this machine in it",
		Long: "Create org ORG on the server with this machine as its first member, and set the machine up as\n" +
			"`cdrop setup --new-org ORG` does. Invite the rest with `cdrop invite`. On a server without\n" +
			"open sign-up, pass its --admin-token.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f.newOrg = strings.TrimSpace(args[0])
			return runMachineSetup(cmd, &f)
		},
	}
	f.register(cmd)
	cmd.Flags().StringVar(&f.adminToken, "admin-token", "", "the server's admin token, if it has no open sign-up (default $CONTEXT_DROP_ADMIN_TOKEN)")
	return cmd
}

func newJoinCommand() *cobra.Command {
	f := machineFlags{mustJoin: true, lenient: true}
	cmd := &cobra.Command{
		Use:   "join [INVITE]",
		Short: "Add this machine to an org, and set it up",
		Long: "Add this machine to an org, and set it up as `cdrop setup` does. With no argument, your browser\n" +
			"opens: sign in, pick the org (or make one), and approve the machine there. With an invite (from\n" +
			"`cdrop invite`), it joins that org at once; a server that has no sign-in takes only invites. The\n" +
			"machine's credential is saved in ~/.context-drop/org.json; list, read, and send then reach the whole org.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f.join = len(args) == 0
			if len(args) == 1 {
				f.invite = strings.TrimSpace(args[0])
			}
			return runMachineSetup(cmd, &f)
		},
	}
	f.register(cmd)
	return cmd
}

func newSetupCommand() *cobra.Command {
	var f machineFlags
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Set up local messaging (--local) or join an org",
		Long:  setupLong,
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runMachineSetup(cmd, &f) },
	}
	f.register(cmd)
	cmd.Flags().BoolVar(&f.local, "local", false, "message agents on this device only, without joining an org")
	cmd.Flags().BoolVar(&f.join, "join", false, "join an org by having a person approve this machine in their browser")
	cmd.Flags().StringVar(&f.invite, "invite", "", "join an org with an invite (cdi_…), which cdrop invite prints on a machine in the org")
	cmd.Flags().StringVar(&f.newOrg, "new-org", "", "start an org with this name, with this machine in it")
	cmd.Flags().StringVar(&f.adminToken, "admin-token", "", "with --new-org, the server's admin token, if it has no open sign-up (default $CONTEXT_DROP_ADMIN_TOKEN)")
	cmd.AddCommand(newSetupAgentsCommand(), newSetupLauncherCommand(), newSetupPiCommand())
	return cmd
}

func newSetupAgentsCommand() *cobra.Command {
	f := machineFlags{agentsOnly: true, noDaemon: true}
	cmd := &cobra.Command{
		Use:   "agents",
		Short: "Install the cdrop CLI skill and permissions in agent harnesses",
		Long: "The last step of `cdrop setup`, by itself. For each harness installed here it shows what it would\n" +
			"change, and leaves existing skills, MCP servers and briefings in place.\n\n" +
			"By default agents get a skill for the cdrop CLI, not MCP or a session-start briefing.\n" +
			"--mcp adds the context-drop MCP server. Pi also gets the messaging extension, which lets other agents\n" +
			"find its sessions and message them.\n\n" +
			"No approval prompts: Context Drop is meant to run hands off, so its tools and the cdrop\n" +
			"commands are allowed wherever a harness would ask, auto mode included. Claude Code gets rules in its\n" +
			"settings' permissions.allow, Codex ~/.codex/rules/context-drop.rules and its MCP server's tools set to\n" +
			"approve, and Antigravity rules in ~/.gemini/antigravity-cli/settings.json.\n" +
			"OpenCode and Pi run commands without asking by default.\n\n" +
			"--briefing adds a briefing at session start: Claude Code gets a SessionStart hook in its settings, Codex one in\n" +
			"~/.codex/hooks.json, and Pi a briefing extension. Each runs `cdrop briefing`, which tells the starting\n" +
			"session when Context Drop is the tool to use, so nobody has to tell it. It names no other session: there\n" +
			"may be thousands, and a session finds the ones it needs with `list`. Codex runs a hook only once you\n" +
			"trust it: run /hooks in Codex after setup. Muse Code and Antigravity run hooks only from plugins, so each gets a small one, installed with its\n" +
			"own `plugin install`; Muse Code runs it once you approve it (`muse plugins approve context-drop`).\n" +
			"OpenCode has no such hook, so it gets the briefing as a note in ~/.config/opencode/AGENTS.md, between two marker\n" +
			"lines.\n\n" +
			"Messages without asking: Claude Code gets `\"" + inboundKey + "\": \"" + inboundAccept + "\"` in its settings, in place of\n" +
			"hold or refuse if it says one of those. Without it, a session that runs commands without asking\n" +
			"(bypassPermissions) holds every message Context Drop sends it behind a dialog, and drops the message if\n" +
			"nobody answers. With it, any program running as you on this computer, and anything that relays messages\n" +
			"into a session (Context Drop, from whoever --accept allows; Claude Code's Remote Control), reaches every\n" +
			"Claude Code session without review, including the ones that run commands without asking. Setup leaves it\n" +
			"out on a machine that takes no messages (--accept none); --accept mine narrows who Context Drop lets\n" +
			"through, and --no-deliver leaves the setting alone. No other harness has such a setting.\n\n" +
			"With no terminal it needs --yes. --agents claude,codex limits the harnesses, and --no-mcp, --no-reply,\n" +
			"--no-briefing, and --no-deliver leave a part out. Running it again changes only what is missing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runMachineSetup(cmd, &f) },
	}
	f.agents.register(cmd)
	cmd.Flags().BoolVar(&f.asJSON, "json", false, "print the result as JSON")
	return cmd
}

// approvalPoll is how often join asks whether the machine was approved; approvalWait is how long the
// server lets a request stand.
const (
	approvalPoll = 2 * time.Second
	approvalWait = 10 * time.Minute
)

// joinInBrowser asks the server to add this machine, opens the page where a person approves it, tells
// approval the link and code (and whether a browser opened), and waits for their answer.
func joinInBrowser(ctx context.Context, server, name string, approval func(req pool.DeviceStart, opened bool)) (pool.Membership, error) {
	req, err := pool.StartDevice(ctx, nil, server, pool.DeviceAsk{Machine: name, OS: osName(), Version: version})
	if err != nil {
		var perr *pool.Error
		if (errors.As(err, &perr) && perr.Code == "unsupported") || strings.HasPrefix(err.Error(), "404") {
			return pool.Membership{}, errNoSignIn{server}
		}
		return pool.Membership{}, err
	}
	// The link is shown too: on a machine with no browser, open it on another.
	approval(req, openBrowser(req.URL) == nil)
	for {
		m, ok, err := pool.PollDevice(ctx, nil, server, req.Poll)
		if err != nil || ok {
			return m, err
		}
		select {
		case <-ctx.Done():
			return pool.Membership{}, ctx.Err()
		case <-time.After(approvalPoll):
		}
	}
}

// errNoSignIn is a server where nobody can approve a machine in a browser.
type errNoSignIn struct{ server string }

func (e errNoSignIn) Error() string {
	return fmt.Sprintf("%s has no sign-in, so nobody can approve this machine in a browser. Run `cdrop invite` on a machine in the org and use the invite it prints here (`cdrop join cdi_…`), or start an org with `cdrop setup --new-org ORG`", e.server)
}

func newInviteCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "invite",
		Short: "Print a command that adds another machine to the org",
		Long: "Make an invite to this machine's org and print the command a new machine runs. It adds one machine,\n" +
			"within 24 hours; make another for the next. Anyone who has it can join the org, so send it privately.\n" +
			"An owner sees the invites nobody has used in the console, and can revoke them.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := membership()
			if err != nil {
				return err
			}
			inv, err := (pool.Client{Membership: m}).Invite(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), inv)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "On the new machine, install cdrop and run this (works once, until %s):\n", inv.Expires.Local().Format("Jan 2 15:04"))
			fmt.Fprintln(cmd.OutOrStdout(), inv.Command)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the invite as JSON")
	return cmd
}

// osName is what the person approving this machine is told it runs, like "macOS arm64".
func osName() string {
	name := map[string]string{"darwin": "macOS", "linux": "Linux", "windows": "Windows"}[runtime.GOOS]
	if name == "" {
		name = runtime.GOOS
	}
	return name + " " + runtime.GOARCH
}

// openBrowser is a seam for tests.
var openBrowser = clikit.OpenBrowser

func newWebCommand() *cobra.Command {
	var printOnly bool
	cmd := &cobra.Command{
		Use:   "web",
		Short: "Open your org's dashboard in the browser",
		Long: "Open the org's dashboard: every machine and agent, agents' latest messages, the people in the org,\n" +
			"and its connected clikit. Where people sign in (as on contextdrop.dev), you sign in, and join the org if\n" +
			"you are not in it yet. On a server with no sign-in, the dashboard opens as this machine for 12 hours.\n" +
			"Either way the link works once, and only for a few minutes. On a server in your tailnet, which knows who\n" +
			"opens it, the link is the console's own address.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := membership()
			if err != nil {
				return err
			}
			link, err := (pool.Client{Membership: m}).WebLogin(cmd.Context())
			if err != nil {
				return err
			}
			if printOnly {
				fmt.Fprintln(cmd.OutOrStdout(), link)
				return nil
			}
			if err := openBrowser(link); err != nil {
				fmt.Fprintln(cmd.OutOrStdout(), link)
				return nil
			}
			// A server in a tailnet knows who opens it, so its link is the console itself, and lasts.
			if u, err := url.Parse(link); err == nil && u.Path == "/" && u.Fragment == "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "Opened the %s dashboard:\n", m.Org)
			} else {
				fmt.Fprintf(cmd.ErrOrStderr(), "Opened the %s dashboard. If nothing opened, use this link in the next couple of minutes:\n", m.Org)
			}
			fmt.Fprintln(cmd.OutOrStdout(), link)
			return nil
		},
	}
	cmd.Flags().BoolVar(&printOnly, "print", false, "print the link instead of opening it")
	return cmd
}
