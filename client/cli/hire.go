package cli

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
)

// hireEnv is what the hire commands ask of the machine they run on, which a test answers for.
type hireEnv struct {
	// org is this machine's org membership, or an error saying how to join one.
	org func() (pool.Membership, error)
	// wizard opens the pages a command asks a person several things with. It returns nil where there is
	// no terminal to draw them on: the command then takes flags.
	wizard func(cmd *cobra.Command) wizardPages
	// The rest read and change who may start agents on this machine, and where: see starters.go.
	letStart        func(who string, on bool) (changed bool, err error)
	starters        func() (who []string, installed bool)
	startFolders    func(who string) (named, shared []string)
	setStartFolders func(who string, dirs []string) error
	startArgs       func(who string) bool
	setStartArgs    func(who string, on bool) error
}

// machineHireEnv is the hireEnv of the machine cdrop runs on.
var machineHireEnv = hireEnv{org: orgMembership, wizard: openHireWizard, letStart: letStart, starters: starters,
	startFolders: startFolders, setStartFolders: setStartFolders, startArgs: startArgs, setStartArgs: setStartArgs}

// client is the org client for a command: a change that needs an owner's approval asks for it.
func (e hireEnv) client(cmd *cobra.Command) (pool.Client, pool.Membership, error) {
	m, err := e.org()
	return orgClient(cmd, m), m, err
}

// hireCommand is `cdrop hire`.
func hireCommand(env hireEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hire",
		Short: "Create a hire: always on, remembers its conversation",
		Long: "A hire is an agent the org's server keeps running: it remembers its conversation. It reads and\n" +
			"messages the org's agents, answers people through connected extensions, and can have a computer of its own\n" +
			"(an E2B sandbox) to run commands on. Choose\n" +
			"what it is given: its machines, its channels, and its tools.\n\n" +
			"What it thinks and works with is saved once, with `cdrop hire credentials`: a plan you pay for, model keys,\n" +
			"and an E2B key. After that `cdrop hire create NAME` asks for nothing.\n\n" +
			"Once made it is an agent like any other: `cdrop list` shows it, `read` shows what it did, and\n" +
			"`cdrop send agent-NAME \"…\"` messages it.",
	}
	cmd.AddCommand(hireRenameCommand(env), hireAppCommand(env), hirePermissionsCommand(env))
	cmd.AddCommand(hireCreateCommand(env), hireEditCommand(env), hireListCommand(env), startHereCommand(env), hireCredentialsCommand(env), hireRemoveCommand(env))
	return cmd
}

// The link selects a machine. The browser signs in separately and the server checks ownership.
func hirePermissionsCommand(env hireEnv) *cobra.Command {
	var printOnly bool
	cmd := &cobra.Command{
		Use:   "permissions [NAME]",
		Short: "Review, request or revoke a hire's access to this machine in the console",
		Long: "Open this joined machine's Hire Permissions in the console. Choose a hire there or name one here. " +
			"Sign in as the machine owner to request, approve or revoke access. " +
			"Opening the link never grants access or changes the local daemon.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := env.org()
			if err != nil {
				return err
			}
			u, err := url.Parse(m.Server)
			if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
				return errors.New("invalid joined server URL")
			}
			q := url.Values{"org": {m.Org}, "hire_access": {m.Machine}}
			if len(args) != 0 {
				q.Set("hire", args[0])
			}
			u.Path, u.RawPath, u.RawQuery, u.Fragment = "/", "", q.Encode(), ""
			showLink(cmd, u.String(), !printOnly)
			return nil
		},
	}
	cmd.Flags().BoolVar(&printOnly, "print", false, "print the console link without opening it")
	return cmd
}

// hireFlags are the settings `create` and `edit` take.
type hireFlags struct {
	key, provider, model, baseURL, e2bKey  string
	machines, repos, channels, allow, deny []string
	prompt, promptFile                     string
	front                                  bool
}

func (f *hireFlags) add(cmd *cobra.Command, edit bool) {
	fs := cmd.Flags()
	fs.StringVar(&f.key, "key", "", "an API key of its own for the model, or `saved` for saved credentials (default: saved credentials, then the server's model, or asks)")
	fs.StringVar(&f.provider, "provider", "", "whose key it is: anthropic, openai, google, xai, meta, openrouter, or dari for a Dari router (default: told from the key); or a subscription you connected, as `cdrop hire credentials` lists it, which takes no key")
	fs.StringVar(&f.model, "model", "", "the model (default: the provider's usual one)")
	fs.StringVar(&f.baseURL, "base-url", "", "an OpenAI-compatible endpoint to use instead of a provider, which needs --model and --key; with a Dari key, the router's endpoint (default: the account's default router)")
	fs.StringSliceVar(&f.repos, "repos", nil, "repositories its tools may access: owner/repo names, all, or none")
	fs.StringSliceVar(&f.machines, "machines", nil, "machines whose agents it reads and messages: names, all, or none (default: none)")
	fs.StringSliceVar(&f.channels, "channels", nil, "channels it posts in and reads: #names or IDs, all, or none (default: none; it still answers where it is messaged)")
	fs.StringSliceVar(&f.deny, "deny", nil, "tools to take away: "+strings.Join(hireapi.Tools, ", "))
	fs.StringSliceVar(&f.allow, "allow", nil, "tools to enable, including opt-in app tools; an extension's name (linear) for all it has now, or linear:read for the ones that only read")
	fs.BoolVar(&f.front, "front", false, "take what people say to the org's messaging app")
	promptHelp := "what it is told to do and be, added to its system prompt"
	if edit {
		promptHelp += " (empty takes it away)"
	}
	fs.StringVar(&f.prompt, "prompt", "", promptHelp)
	fs.StringVar(&f.promptFile, "prompt-file", "", "read its prompt from a file, or from standard input with -")
	fs.StringVar(&f.e2bKey, "e2b-key", "", "an E2B API key of its own for its computer, an E2B sandbox, or `saved` for the saved one (default: the saved key, then the server's account)")
}

// settings turns the flags that were given into Settings.
func (f *hireFlags) settings(cmd *cobra.Command, name string) (hireapi.Settings, error) {
	fs := cmd.Flags()
	in := hireapi.Settings{Name: name, Key: strings.TrimSpace(f.key), E2BKey: strings.TrimSpace(f.e2bKey),
		Model: hireapi.Model{Provider: f.provider, Model: f.model, BaseURL: f.baseURL}, Repos: f.repos, Allow: f.allow, Deny: f.deny}
	// `saved` in place of a key puts it on saved credentials (see credentials.go).
	if strings.EqualFold(in.Key, savedWord) {
		in.Key, in.KeySaved = "", true
	}
	if strings.EqualFold(in.E2BKey, savedWord) {
		in.E2BKey, in.E2BSaved = "", true
	}
	if fs.Changed("repos") && len(f.repos) == 0 {
		return in, errors.New("give --repos owner/repo, all or none")
	}
	if fs.Changed("machines") {
		in.Machines = f.machines
		if len(in.Machines) == 1 && in.Machines[0] == "all" {
			in.Machines = []string{hireapi.All}
		}
	}
	if fs.Changed("front") {
		in.Front = &f.front
	}
	if fs.Changed("prompt") && fs.Changed("prompt-file") {
		return in, errors.New("give its prompt with --prompt or --prompt-file, not both")
	}
	switch {
	case fs.Changed("prompt"):
		in.Prompt = &f.prompt
	case fs.Changed("prompt-file"):
		var b []byte
		var err error
		if f.promptFile == "-" {
			b, err = io.ReadAll(cmd.InOrStdin())
		} else {
			b, err = os.ReadFile(f.promptFile)
		}
		if err != nil {
			return in, fmt.Errorf("its prompt: %w", err)
		}
		text := string(b)
		in.Prompt = &text
	}
	if fs.Changed("channels") {
		for _, ch := range f.channels {
			ch = strings.TrimSpace(ch)
			switch {
			case ch == "all" || ch == hireapi.All:
				in.Channels = []string{hireapi.All}
			case ch == hireapi.None:
				in.Channels = []string{hireapi.None}
			case ch != "":
				in.Channels = append(in.Channels, ch)
			}
		}
	}
	return in, nil
}

// postHire sends a create or edit. What the server lacks and only the org can give, a model's key and an E2B
// key for its computer, a person at a terminal is asked for: on the wizard's pages where there is a
// terminal to draw them on, and at a prompt otherwise.
func postHire(cmd *cobra.Command, env hireEnv, c pool.Client, path string, in hireapi.Settings) (hireapi.Status, error) {
	var st hireapi.Status
	err := c.Post(cmd.Context(), path, in, &st)
	if !modelFailed(err) && !needsComputer(err) {
		return st, err
	}
	if w := env.wizard(cmd); w != nil {
		defer w.Close()
		return sendAsking(w, in, &modelPages{w: w}, func(in hireapi.Settings) (hireapi.Status, error) {
			return sendHire(w, c, "Setting Up "+in.Name, path, in)
		})
	}
	if !stdinIsTerminal(cmd) {
		return st, err
	}
	stdin := bufio.NewReader(cmd.InOrStdin())
	for range 3 { // a key of each kind, and one more for a slip
		var perr *pool.Error
		errors.As(err, &perr)
		switch {
		case needsComputer(err):
			fmt.Fprintln(cmd.ErrOrStderr(), "A hire has a computer of its own, an E2B sandbox, and this server has no E2B account for it. Paste an E2B API key (they are made at e2b.dev). `cdrop hire credentials set --org --e2b-key KEY` saves one for shared agents.")
			if in.E2BKey, err = readSecret(cmd, stdin, "E2B API key: "); err != nil {
				return st, err
			}
			if in.E2BKey == "" {
				return st, errors.New("no key given")
			}
		case perr != nil && perr.Code == "key_required":
			fmt.Fprintln(cmd.ErrOrStderr(), "A hire needs a model. Paste an API key from Anthropic, OpenAI, Google, xAI, Meta, OpenRouter, or Dari. `cdrop hire credentials set --org --key KEY` saves one for shared agents.")
			if in.Key, err = readSecret(cmd, stdin, "API key: "); err != nil {
				return st, err
			}
			if in.Key == "" {
				return st, errors.New("no key given")
			}
		default:
			return st, err
		}
		if err = c.Post(cmd.Context(), path, in, &st); err == nil {
			return st, nil
		}
	}
	return st, err
}

func hireCreateCommand(env hireEnv) *cobra.Command {
	var f hireFlags
	var startHere, noOpen bool
	cmd := &cobra.Command{
		Use:   "create [NAME]",
		Short: "Make a hire",
		Long: "With no NAME, at a terminal, it asks: a name, which model, the machines it reaches, and whether it\n" +
			"may start agents on this machine. Each is a list to pick from. With a NAME it asks nothing but a model, where the\n" +
			"server has none, and takes the rest from flags.\n\n" +
			"No machines are granted by default. Select a subscription explicitly with --provider and --model. With credentials saved (`cdrop hire credentials`), or on a server with a model of its own for hires,\n" +
			"that is all. Otherwise you bring the model: an API key from\n" +
			"Anthropic, OpenAI, Google, xAI, Meta, or OpenRouter (--key, or paste it when asked), a Dari router (a Routing --key, and\n" +
			"--base-url for a router other than the account's default), or any OpenAI-compatible endpoint (--base-url, --model,\n" +
			"--key). The server tries the model first, and keeps the key sealed.",
		Example: "  cdrop hire create ops\n" +
			"  cdrop hire create sam --machines laptop\n" +
			"  cdrop hire create releases --channels '#deploys,#releases' --machines ci-runner --deny send_to_agents\n" +
			"  cdrop hire create triage --prompt 'You triage bug reports. Ask the owning agent before answering.'\n" +
			"  cdrop hire create docs --prompt-file docs-agent.md",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, m, err := env.client(cmd)
			if err != nil {
				return err
			}
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			in, err := f.settings(cmd, name)
			if err != nil {
				return err
			}

			var st hireapi.Status
			if name != "" {
				st, err = postHire(cmd, env, c, "agents/create", in)
			} else if w := env.wizard(cmd); w != nil {
				_, err = createWizard(cmd, env, w, c, in, startHere, noOpen)
				w.Close()
				return err
			} else {
				err = errors.New("name it: `cdrop hire create NAME`. Run it with no name at a terminal to be asked for everything")
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Made hire %s in org %s.\n\n", st.Name, m.Org)
			h := startHereOf(env, c)
			if startHere {
				// Its row below then says this machine lets it.
				if !h.reaches(st.Machines) {
					fmt.Fprintf(cmd.ErrOrStderr(), "It was not given %s, so --start-here changed nothing: it starts agents only on its machines.\n\n", m.Machine)
				} else if err := startHereNow(h, st); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "It was made, but %s does not let it start agents yet: %v\n\n", m.Machine, err)
				}
			}
			describeHire(cmd.ErrOrStderr(), st, h.row(st))
			showPendingApps(cmd, st.Apps, !noOpen)
			return nil
		},
	}
	f.add(cmd, false)
	cmd.Flags().BoolVar(&startHere, "start-here", false, "let it start and stop agents on this machine, in the folder this is run in (`cdrop hire start-here` names others, on any machine)")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "print app approval links without opening them in a browser")
	return cmd
}

func showPendingApps(cmd *cobra.Command, apps []hireapi.StatusApp, open bool) {
	for _, a := range apps {
		if a.InstallURL == "" {
			continue
		}
		where := cmp.Or(a.Title, a.Kind)
		fmt.Fprintf(cmd.OutOrStdout(), "\nApprove %s on %s:\n%s\n", a.Name, where, a.InstallURL)
		if open {
			if err := openBrowser(a.InstallURL); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Open the link above yourself: %v\n", err)
			}
		}
	}
}

func hireEditCommand(env hireEnv) *cobra.Command {
	var f hireFlags
	cmd := &cobra.Command{
		Use:   "edit NAME",
		Short: "Change what a hire is given",
		Long: "Changes a hire. Only the flags given change; it starts again with them before its next message.\n" +
			"With no flags, at a terminal, it asks what to change: its model, the machines it reaches, or its computer.",
		Example: "  cdrop hire edit ops --channels all\n" +
			"  cdrop hire edit ops --prompt-file ops.md\n" +
			"  cdrop hire edit ops --prompt ''\n" +
			"  cdrop hire edit ops --deny bash --allow send_to_agents\n" +
			"  cdrop hire edit sam --people org --machines all",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.client(cmd)
			if err != nil {
				return err
			}
			in, err := f.settings(cmd, args[0])
			if err != nil {
				return err
			}
			var st hireapi.Status
			if w := env.wizard(cmd); w != nil && cmd.Flags().NFlag() == 0 {
				st, err = editWizard(cmd, w, c, args[0])
				w.Close()
			} else {
				st, err = postHire(cmd, env, c, "agents/edit", in)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Changed hire %s.\n\n", st.Name)
			describeHire(cmd.ErrOrStderr(), st, startHereOf(env, c).row(st))
			return nil
		},
	}
	f.add(cmd, true)
	return cmd
}

func hireListCommand(env hireEnv) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "Show the org's hires and what each was given",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.client(cmd)
			if err != nil {
				return err
			}
			var l hireapi.List
			if err := c.Post(cmd.Context(), "agents/list", struct{}{}, &l); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), l)
			}
			out := cmd.OutOrStdout()
			switch {
			case len(l.Agents) == 0:
				fmt.Fprintf(out, "Org %s has no hire. Make one with `cdrop hire create NAME`.\n", m.Org)
				return nil
			}
			h := startHereOf(env, c)
			for i, st := range l.Agents {
				if i > 0 {
					fmt.Fprintln(out)
				}
				fmt.Fprintf(out, "%s\n\n", st.Name)
				describeHire(out, st, h.row(st))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func hireRemoveCommand(env hireEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "remove NAME",
		Aliases: []string{"rm"},
		Short:   "Remove a hire, and throw its computer away",
		Long:    "Removes a hire, deletes its extension apps, and throws its computer and conversation away. One made again under the same name is a new agent: nothing meant for this one reaches it.",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.client(cmd)
			if err != nil {
				return err
			}
			var out struct{ Apps, Removed string }
			if err := c.Post(cmd.Context(), "agents/remove", map[string]any{"name": args[0]}, &out); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Removed hire %s.\n", args[0])
			if out.Apps != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "Its messaging app is still there (%s).\n", out.Apps)
			}
			// This machine stops letting it start agents: another made under the name is not the one it let in.
			if said := startHereOf(env, c).forget(cmp.Or(out.Removed, args[0])); said != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), said)
			}
			return nil
		},
	}
	return cmd
}

// describeHire prints what a hire is and was given, one thing a line: a label, then what it is,
// wrapped under itself so a long list of tools stays in its column. starts, where not empty, says
// whether the machine this is printed on lets it start agents.
func describeHire(w io.Writer, st hireapi.Status, starts string) {
	machines := strings.Join(st.Machines, ", ")
	switch machines {
	case "":
		machines = "none"
	case hireapi.All:
		machines = "every machine"
	}
	model := st.Model.Model
	switch {
	case st.Model.Provider == "":
	case st.Model.Provider == hireapi.Dari:
		model = "the account's default Dari router"
		if u, err := url.Parse(st.Model.BaseURL); err == nil && u.Host != "" {
			model = "the Dari router at " + strings.TrimRight(u.Host+u.Path, "/")
		}
	case st.Model.Provider == hireapi.Custom:
		// An endpoint of the org's own: where it is says more than "custom".
		at := st.Model.BaseURL
		if u, err := url.Parse(at); err == nil && u.Host != "" {
			at = u.Host
		}
		model += " (at " + at + ")"
	case st.KeyFrom != "" && hireapi.IsSub(st.Model.Provider):
		model += " (" + savedOf(st.KeyFrom) + " " + st.Model.Provider + " subscription)"
	case st.KeyFrom != "":
		model += " (" + st.Model.Provider + ", " + savedOf(st.KeyFrom) + " saved key)"
	case st.OwnKey:
		model += " (" + st.Model.Provider + ", the org's key)"
	default:
		model += " (" + st.Model.Provider + ", this server's)"
	}
	channels := strings.Join(st.Channels, ", ")
	if channels == "" {
		channels = "none of its own; it answers where it is messaged"
	}
	// One made before every agent had a computer may have none yet.
	computer := fmt.Sprintf("none yet; give it one with `cdrop hire edit %s --e2b-key KEY`", st.Name)
	if st.Sandbox {
		computer = "an E2B sandbox, made when it first needs one"
		if st.E2BFrom != "" {
			computer += ", on " + savedOf(st.E2BFrom) + " saved E2B key"
		}
	}
	rows := [][2]string{
		{"id", st.Agent},
		{"model", model},
		{"reaches", "agents on " + machines},
		{"channels", channels},
		{"computer", computer},
		{"tools", strings.Join(st.Tools, ", ")},
	}
	if len(st.Repos) > 0 {
		names := strings.Join(st.Repos, ", ")
		if names == hireapi.All {
			names = "all"
		}
		rows = append(rows, [2]string{"repositories", names})
	}
	if len(st.Denied) > 0 {
		rows = append(rows, [2]string{"taken away", strings.Join(st.Denied, ", ")})
	}
	if starts != "" {
		rows = append(rows, [2]string{"starts", starts})
	}
	if st.Prompt != "" {
		rows = append(rows, [2]string{"prompt", promptSummary(st.Prompt)})
	}
	if st.Front {
		rows = append(rows, [2]string{"messaging", "takes what people say to the org's messaging app"})
	}
	if st.Waiting > 0 {
		rows = append(rows, [2]string{"waiting", fmt.Sprintf("%d messages", st.Waiting)})
	}
	if st.Parked != nil {
		scope := "paused conversation"
		if !st.Parked.ActiveScope {
			scope = "earlier scope; current conversations continue"
		}
		rows = append(rows, [2]string{"parked", fmt.Sprintf("%d unresolved (%s)", st.Parked.Inputs, scope)})
	}
	if st.Failed != "" {
		if st.Parked != nil {
			rows = append(rows, [2]string{"notice", st.Failed})
		} else {
			rows = append(rows, [2]string{"failed", "its model could not answer the last message: " + st.Failed})
		}
	}
	printRows(w, rows)
}

// savedOf is whose saved credentials an agent is on, as a possessive: from is "org" or a person's name.
func savedOf(from string) string {
	if from == hireapi.CredsOrg {
		return "the org's"
	}
	return from + "'s"
}

// promptSummary is the start of a prompt, on one line.
func promptSummary(p string) string {
	line := strings.Join(strings.Fields(p), " ")
	if r := []rune(line); len(r) > 200 {
		line = string(r[:200]) + "…"
	}
	return line
}

// printRows prints rows of a label and a value, the values in one column and wrapped under themselves at
// the terminal's width.
func printRows(w io.Writer, rows [][2]string) {
	label := 0
	for _, r := range rows {
		label = max(label, len(r[0]))
	}
	room := max(lineWidth(w)-label-4, 30)
	for _, r := range rows {
		lines := wrapWords(r[1], room)
		if len(lines) == 0 {
			lines = []string{""} // a label with nothing beside it still has its line
		}
		for i, line := range lines {
			name := ""
			if i == 0 {
				name = r[0]
			}
			fmt.Fprintf(w, "  %-*s  %s\n", label, name, line)
		}
	}
}

// lineWidth is how wide to print on w: its terminal's width, or 100 where it is none.
func lineWidth(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		if cols, _, err := term.GetSize(int(f.Fd())); err == nil && cols > 0 {
			return min(cols, 120)
		}
	}
	return 100
}

func hireRenameCommand(env hireEnv) *cobra.Command {
	return &cobra.Command{
		Use:   "rename NAME NEW-NAME",
		Short: "Rename a hire, keeping its old address working",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.client(cmd)
			if err != nil {
				return err
			}
			var out struct{ Name, Apps string }
			if err := c.Post(cmd.Context(), "agents/rename", hireapi.RenameRequest{Name: args[0], NewName: args[1]}, &out); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Renamed %s to %s. Message it at %s.\n", args[0], out.Name, hireapi.Machine(out.Name))
			if out.Apps != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s.\n", out.Apps)
			}
			return nil
		},
	}
}
