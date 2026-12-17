package hires

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"contextdrop.dev/context-drop/internal/clikit"
	"contextdrop.dev/context-drop/internal/pool"
)

// Command is `cdrop hire`.
func Command(env clikit.CLI) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hire",
		Short: "Give the org, or yourself, a hire: always on, remembers its conversation",
		Long: "A hire is an agent the org's server keeps running: it remembers its conversation. It reads and\n" +
			"messages the org's agents, answers people through connected extensions, and can have a computer of its own\n" +
			"(an E2B sandbox) to run commands on. Make one for the org, or one that works only for you (--personal), and choose\n" +
			"what it is given: its machines, who it messages, its channels, and its tools.\n\n" +
			"What it thinks and works with is saved once, with `cdrop hire credentials`: a connection with Dari, model keys,\n" +
			"and an E2B key. After that `cdrop hire create NAME` asks for nothing.\n\n" +
			"Once made it is an agent like any other: `cdrop list` shows it, `read` shows what it did, and\n" +
			"`cdrop send agent-NAME \"…\"` messages it.",
	}
	cmd.AddCommand(renameCommand(env), appCommand(env))
	cmd.AddCommand(createCommand(env), editCommand(env), listCommand(env), startHereCommand(env), credentialsCommand(env), keyCommand(env), removeCommand(env))
	return cmd
}

// flags are the settings `create` and `edit` take.
type flags struct {
	key, provider, model, baseURL, e2bKey  string
	machines, repos, channels, allow, deny []string
	people, prompt, promptFile             string
	front                                  bool
}

func (f *flags) add(cmd *cobra.Command, edit bool) {
	fs := cmd.Flags()
	fs.StringVar(&f.key, "key", "", "an API key of its own for the model, or `saved` for saved credentials (default: saved credentials, then the server's model, or asks)")
	fs.StringVar(&f.provider, "provider", "", "whose key it is: anthropic, openai, google, xai, meta, openrouter, or dari for a Dari router (default: told from the key); or a subscription you connected, as `cdrop hire credentials` lists it, which takes no key")
	fs.StringVar(&f.model, "model", "", "the model (default: the provider's usual one)")
	fs.StringVar(&f.baseURL, "base-url", "", "an OpenAI-compatible endpoint to use instead of a provider, which needs --model and --key; with a Dari key, the router's endpoint (default: the account's default router)")
	fs.StringSliceVar(&f.repos, "repos", nil, "repositories its tools may access: owner/repo names, all, or none")
	fs.StringSliceVar(&f.machines, "machines", nil, "machines whose agents it reads and messages: names, all, or mine (default: yours for --personal, else all)")
	fs.StringVar(&f.people, "people", "", "who it messages directly and hears from: owner (only you) or org (anyone) (default: owner for --personal, else org)")
	fs.StringSliceVar(&f.channels, "channels", nil, "channels it posts in and reads: #names or IDs, all, or none (default: none; it still answers where it is messaged)")
	fs.StringSliceVar(&f.deny, "deny", nil, "tools to take away: "+strings.Join(Tools, ", "))
	fs.StringSliceVar(&f.allow, "allow", nil, "tools to enable, including opt-in app tools")
	fs.BoolVar(&f.front, "front", false, "take what people say to the org's messaging app (default: the org's first hire does)")
	promptHelp := "what it is told to do and be, added to its system prompt"
	if edit {
		promptHelp += " (empty takes it away)"
	}
	fs.StringVar(&f.prompt, "prompt", "", promptHelp)
	fs.StringVar(&f.promptFile, "prompt-file", "", "read its prompt from a file, or from standard input with -")
	fs.StringVar(&f.e2bKey, "e2b-key", "", "an E2B API key of its own for its computer, an E2B sandbox, or `saved` for the saved one (default: the saved key, then the server's account)")
}

// settings turns the flags that were given into Settings, resolving Slack channel names to IDs.
func (f *flags) settings(cmd *cobra.Command, c pool.Client, name string) (Settings, error) {
	fs := cmd.Flags()
	in := Settings{Name: name, Key: strings.TrimSpace(f.key), E2BKey: strings.TrimSpace(f.e2bKey), People: f.people,
		Model: Model{Provider: f.provider, Model: f.model, BaseURL: f.baseURL}, Repos: f.repos, Allow: f.allow, Deny: f.deny}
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
			in.Machines = []string{All}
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
			case ch == "all" || ch == All:
				in.Channels = []string{All}
			case ch == None:
				in.Channels = []string{None}
			case ch != "":
				in.Channels = append(in.Channels, ch)
			}
		}
	}
	return in, nil
}

// post sends a create or edit. What the server lacks and only the org can give, a model's key and an E2B
// key for its computer, a person at a terminal is asked for: on the wizard's pages where there is a
// terminal to draw them on, and at a prompt otherwise.
func post(cmd *cobra.Command, env clikit.CLI, c pool.Client, path string, in Settings) (Status, error) {
	var st Status
	err := c.Post(cmd.Context(), path, in, &st)
	if !modelFailed(err) && !needsComputer(err) {
		return st, err
	}
	if w := wizardFor(env, cmd); w != nil {
		defer w.Close()
		return sendAsking(w, in, &modelPages{w: w}, func(in Settings) (Status, error) { return send(w, c, "Setting Up "+in.Name, path, in) })
	}
	if !clikit.StdinIsTerminal(cmd) {
		return st, err
	}
	stdin := bufio.NewReader(cmd.InOrStdin())
	for range 3 { // a key of each kind, and one more for a slip
		var perr *pool.Error
		errors.As(err, &perr)
		switch {
		case needsComputer(err):
			fmt.Fprintln(cmd.ErrOrStderr(), "A hire has a computer of its own, an E2B sandbox, and this server has no E2B account for it. Paste an E2B API key (they are made at e2b.dev). `cdrop hire credentials set --e2b-key KEY` saves one for every agent.")
			if in.E2BKey, err = clikit.ReadSecret(cmd, stdin, "E2B API key: "); err != nil {
				return st, err
			}
			if in.E2BKey == "" {
				return st, errors.New("no key given")
			}
		case perr != nil && perr.Code == "key_required":
			fmt.Fprintln(cmd.ErrOrStderr(), "A hire needs a model. Paste an API key from Anthropic, OpenAI, Google, xAI, Meta, OpenRouter, or Dari. `cdrop hire credentials set --key KEY` saves one for every agent.")
			if in.Key, err = clikit.ReadSecret(cmd, stdin, "API key: "); err != nil {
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

func createCommand(env clikit.CLI) *cobra.Command {
	var f flags
	var personal, startHere, noOpen bool
	cmd := &cobra.Command{
		Use:   "create [NAME]",
		Short: "Make a hire for the org, or for yourself",
		Long: "With no NAME, at a terminal, it asks: a name, whom it is for, which model, the machines it reaches, and whether it\n" +
			"may start agents on this machine. Each is a list to pick from. With a NAME it asks nothing but a model, where the\n" +
			"server has none, and takes the rest from flags.\n\n" +
			"Makes a hire named NAME. With --personal it works for you: it hears from you, messages only you\n" +
			"directly, and reads and messages the agents on your machines. Without it, it works for the org: anyone may message\n" +
			"it, and it reads every machine. Every flag narrows or widens that.\n\n" +
			"With credentials saved (`cdrop hire credentials`), or on a server with a model of its own for hires,\n" +
			"that is all. Otherwise you bring the model: an API key from\n" +
			"Anthropic, OpenAI, Google, xAI, Meta, or OpenRouter (--key, or paste it when asked), a Dari router (a Routing --key, and\n" +
			"--base-url for a router other than the account's default), or any OpenAI-compatible endpoint (--base-url, --model,\n" +
			"--key). The server tries the model first, and keeps the key sealed.",
		Example: "  cdrop hire create ops\n" +
			"  cdrop hire create sam --personal\n" +
			"  cdrop hire create releases --channels '#deploys,#releases' --machines ci-runner --deny message_agent\n" +
			"  cdrop hire create triage --prompt 'You triage bug reports. Ask the owning agent before answering.'\n" +
			"  cdrop hire create docs --prompt-file docs-agent.md",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			in, err := f.settings(cmd, c, name)
			if err != nil {
				return err
			}
			in.Personal = personal
			var st Status
			if name != "" {
				st, err = post(cmd, env, c, "agents/create", in)
			} else if w := wizardFor(env, cmd); w != nil {
				_, err = createWizard(cmd, env, w, c, in, !cmd.Flags().Changed("personal"), startHere, noOpen)
				w.Close()
				return err
			} else {
				err = errors.New("name it: `cdrop hire create NAME`. Run it with no name at a terminal to be asked for everything")
			}
			if err != nil {
				return err
			}
			whose := "the org's"
			if st.Personal {
				whose = st.Owner + "'s"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Made %s hire %s in org %s.\n\n", whose, st.Name, m.Org)
			h := hereOf(cmd.Context(), env, c)
			if startHere {
				// Its row below then says this machine lets it.
				if !h.reaches(st.Machines, person(st)) {
					fmt.Fprintf(cmd.ErrOrStderr(), "It was not given %s, so --start-here changed nothing: it starts agents only on its machines.\n\n", m.Machine)
				} else if err := startHereNow(h, st); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "It was made, but %s does not let it start agents yet: %v\n\n", m.Machine, err)
				}
			}
			describe(cmd.ErrOrStderr(), st, h.row(st))
			showPendingApps(cmd, st.Apps, !noOpen)
			return nil
		},
	}
	f.add(cmd, false)
	cmd.Flags().BoolVar(&personal, "personal", false, "make it yours: it works for you, not the org")
	cmd.Flags().BoolVar(&startHere, "start-here", false, "let it start and stop agents on this machine, in the folder this is run in (`cdrop hire start-here` names others, on any machine)")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "print app approval links without opening them in a browser")
	return cmd
}

func showPendingApps(cmd *cobra.Command, apps []StatusApp, open bool) {
	for _, a := range apps {
		if a.InstallURL == "" {
			continue
		}
		where := firstOf(a.Title, a.Kind)
		fmt.Fprintf(cmd.OutOrStdout(), "\nApprove %s on %s:\n%s\n", a.Name, where, a.InstallURL)
		if open {
			if err := openLink(a.InstallURL); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Open the link above yourself: %v\n", err)
			}
		}
	}
}

func editCommand(env clikit.CLI) *cobra.Command {
	var f flags
	cmd := &cobra.Command{
		Use:   "edit NAME",
		Short: "Change what a hire is given",
		Long: "Changes a hire. Only the flags given change; it starts again with them before its next message.\n" +
			"With no flags, at a terminal, it asks what to change: its model, the machines it reaches, or its computer.",
		Example: "  cdrop hire edit ops --channels all\n" +
			"  cdrop hire edit ops --prompt-file ops.md\n" +
			"  cdrop hire edit ops --prompt ''\n" +
			"  cdrop hire edit ops --deny bash --allow message_agent\n" +
			"  cdrop hire edit sam --people org --machines all",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			in, err := f.settings(cmd, c, args[0])
			if err != nil {
				return err
			}
			var st Status
			if w := wizardFor(env, cmd); w != nil && cmd.Flags().NFlag() == 0 {
				st, err = editWizard(cmd, w, c, args[0])
				w.Close()
			} else {
				st, err = post(cmd, env, c, "agents/edit", in)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Changed hire %s.\n\n", st.Name)
			describe(cmd.ErrOrStderr(), st, hereOf(cmd.Context(), env, c).row(st))
			return nil
		},
	}
	f.add(cmd, true)
	return cmd
}

func listCommand(env clikit.CLI) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "Show the org's hires and what each was given",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var l List
			if err := c.Post(cmd.Context(), "agents/list", struct{}{}, &l); err != nil {
				return err
			}
			if asJSON {
				return env.JSON(cmd.OutOrStdout(), l)
			}
			out := cmd.OutOrStdout()
			switch {
			case len(l.Agents) == 0:
				fmt.Fprintf(out, "Org %s has no hire. Make one with `cdrop hire create NAME`.\n", m.Org)
				return nil
			}
			h := hereOf(cmd.Context(), env, c)
			for i, st := range l.Agents {
				if i > 0 {
					fmt.Fprintln(out)
				}
				whose := "the org's"
				if st.Personal {
					whose = st.Owner + "'s"
				}
				fmt.Fprintf(out, "%s, %s hire\n\n", st.Name, whose)
				describe(out, st, h.row(st))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func removeCommand(env clikit.CLI) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "remove NAME",
		Aliases: []string{"rm"},
		Short:   "Remove a hire, and throw its computer away",
		Long:    "Removes a hire, deletes its extension apps, and throws its computer and conversation away. One made again under the same name is a new agent: nothing meant for this one reaches it.",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.Client(cmd)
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
			if said := hereOf(cmd.Context(), env, c).forget(firstOf(out.Removed, args[0])); said != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), said)
			}
			return nil
		},
	}
	return cmd
}

// describe prints what a hire is and was given, one thing a line: a label, then what it is,
// wrapped under itself so a long list of tools stays in its column. starts, where not empty, says
// whether the machine this is printed on lets it start agents.
func describe(w io.Writer, st Status, starts string) {
	machines := strings.Join(st.Machines, ", ")
	switch machines {
	case All:
		machines = "every machine"
	case "mine":
		machines = st.Owner + "'s machines"
	}
	people := "anyone in the org may message it"
	if st.People == PeopleOwner {
		people = "only " + st.Owner + " may message it"
	}
	model := st.Model.Model
	switch {
	case st.Model.Provider == "":
	case st.Model.Provider == dariLink && st.OwnKey && st.Model.Model != "" && st.Model.Model != dariRouter:
		model = st.Model.Model + ", of " + plansOf(st.KeyFrom) + ", through Dari Link"
	case st.Model.Provider == dariLink && st.OwnKey:
		model = plansOf(st.KeyFrom) + ", through Dari Link"
	case st.Model.Provider == dariLink:
		model = "Dari Link, not connected yet: connect it on its Model tab in the console"
	case st.Model.Provider == dari:
		model = "the account's default Dari router"
		if u, err := url.Parse(st.Model.BaseURL); err == nil && u.Host != "" {
			model = "the Dari router at " + strings.TrimRight(u.Host+u.Path, "/")
		}
	case st.Model.Provider == custom:
		// An endpoint of the org's own: where it is says more than "custom".
		at := st.Model.BaseURL
		if u, err := url.Parse(at); err == nil && u.Host != "" {
			at = u.Host
		}
		model += " (at " + at + ")"
	case st.KeyFrom != "" && isSub(st.Model.Provider):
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
		{"reaches", "agents on " + machines + "; " + people},
		{"channels", channels},
		{"computer", computer},
		{"tools", strings.Join(st.Tools, ", ")},
	}
	if len(st.Repos) > 0 {
		names := strings.Join(st.Repos, ", ")
		if names == All {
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
	} else if st.Personal {
		rows = append(rows, [2]string{"messaging", "takes " + st.Owner + "'s DMs to the org's messaging app"})
	}
	if st.Waiting > 0 {
		rows = append(rows, [2]string{"waiting", fmt.Sprintf("%d messages", st.Waiting)})
	}
	if st.Failed != "" {
		rows = append(rows, [2]string{"failed", "its model could not answer the last message: " + st.Failed})
	}
	table(w, rows)
}

// savedOf is whose saved credentials an agent is on, as a possessive: from is "org" or a person's name.
func savedOf(from string) string {
	if from == CredsOrg {
		return "the org's"
	}
	return from + "'s"
}

// plansOf is whose plans an agent on Dari Link thinks with: those of the person whose connection it is on, by
// name, or of a person not named for one that keeps a grant of its own.
func plansOf(from string) string {
	if from == "" || from == CredsOrg {
		return "a person's own plans"
	}
	return from + "'s plans"
}

// promptSummary is the start of a prompt, on one line.
func promptSummary(p string) string {
	line := strings.Join(strings.Fields(p), " ")
	if r := []rune(line); len(r) > 200 {
		line = string(r[:200]) + "…"
	}
	return line
}

// table prints rows of a label and a value, the values in one column and wrapped under themselves at
// the terminal's width.
func table(w io.Writer, rows [][2]string) {
	label := 0
	for _, r := range rows {
		label = max(label, len(r[0]))
	}
	room := max(lineWidth(w)-label-4, 30)
	for _, r := range rows {
		for i, line := range wrap(r[1], room) {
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

// wrap breaks text at its spaces into lines of at most width runes; a word longer than that has a line
// to itself.
func wrap(text string, width int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		switch {
		case line == "":
			line = word
		case len([]rune(line))+1+len([]rune(word)) <= width:
			line += " " + word
		default:
			lines, line = append(lines, line), word
		}
	}
	return append(lines, line)
}
