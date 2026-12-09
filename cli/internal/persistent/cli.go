package persistent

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

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// Command is `cdrop agent`.
func Command(env extensions.CLI) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Give the org, or yourself, a persistent agent: always on, with its own Slack bot",
		Long: "A persistent agent is an agent the org's server keeps running, with a Slack bot of its own: it remembers its\n" +
			"conversation. It reads and messages the org's agents, answers people on Slack, and can have a computer of its own\n" +
			"(an E2B sandbox) to run commands on. Make one for the org, or one that works only for you (--personal), and choose\n" +
			"what it is given: its machines, who it messages, its Slack channels, and its tools.\n\n" +
			"Once made it is an agent like any other: `cdrop list` shows it, `read` shows what it did, and\n" +
			"`cdrop send agent-NAME/pi-… \"…\"` messages it. People reach it by @mentioning or DMing its own Slack bot.",
	}
	cmd.AddCommand(createCommand(env), editCommand(env), listCommand(env), slackCommand(env), startHereCommand(env), keyCommand(env), removeCommand(env))
	return cmd
}

// flags are the settings `create` and `edit` take.
type flags struct {
	key, provider, model, baseURL, e2bKey string
	machines, channels, allow, deny       []string
	people, prompt, promptFile            string
	front                                 bool
}

func (f *flags) add(cmd *cobra.Command, edit bool) {
	fs := cmd.Flags()
	fs.StringVar(&f.key, "key", "", "an API key for the model (default: the server's model, or asks)")
	fs.StringVar(&f.provider, "provider", "", "whose key it is: anthropic, openai, google, xai, meta, openrouter, or dari for a Dari router (default: told from the key)")
	fs.StringVar(&f.model, "model", "", "the model (default: the provider's usual one)")
	fs.StringVar(&f.baseURL, "base-url", "", "an OpenAI-compatible endpoint to use instead of a provider, which needs --model and --key; with a Dari key, the router's endpoint (default: the account's default router)")
	fs.StringSliceVar(&f.machines, "machines", nil, "machines whose agents it reads and messages: names, all, or mine (default: yours for --personal, else all)")
	fs.StringVar(&f.people, "people", "", "who it messages directly and hears from: owner (only you) or org (anyone) (default: owner for --personal, else org)")
	fs.StringSliceVar(&f.channels, "channels", nil, "Slack channels it posts in and reads: #names or IDs, all, or none (default: none; it still answers where it is messaged)")
	fs.StringSliceVar(&f.deny, "deny", nil, "tools to take away: "+strings.Join(Tools, ", "))
	if edit {
		fs.StringSliceVar(&f.allow, "allow", nil, "tools to give back")
	}
	fs.BoolVar(&f.front, "front", false, "take what people say to the org's Slack app (default: the org's first persistent agent does)")
	promptHelp := "what it is told to do and be, added to its system prompt"
	if edit {
		promptHelp += " (empty takes it away)"
	}
	fs.StringVar(&f.prompt, "prompt", "", promptHelp)
	fs.StringVar(&f.promptFile, "prompt-file", "", "read its prompt from a file, or from standard input with -")
	fs.StringVar(&f.e2bKey, "e2b-key", "", "an E2B API key for its computer, an E2B sandbox (default: the server's account, where it has one)")
}

// settings turns the flags that were given into Settings, resolving Slack channel names to IDs.
func (f *flags) settings(cmd *cobra.Command, c pool.Client, name string) (Settings, error) {
	fs := cmd.Flags()
	in := Settings{Name: name, Key: strings.TrimSpace(f.key), E2BKey: strings.TrimSpace(f.e2bKey), People: f.people,
		Model: Model{Provider: f.provider, Model: f.model, BaseURL: f.baseURL}, Allow: f.allow, Deny: f.deny}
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
			case slackChannel.MatchString(ch):
				in.Channels, in.ChannelNames = append(in.Channels, ch), append(in.ChannelNames, ch)
			default:
				if !strings.HasPrefix(ch, "#") {
					ch = "#" + ch
				}
				var res pool.SlackReadResult
				if err := c.Post(cmd.Context(), "slack/read", map[string]any{"target": ch, "limit": 1}, &res); err != nil {
					return in, fmt.Errorf("channel %s on Slack: %w", ch, err)
				}
				in.Channels, in.ChannelNames = append(in.Channels, res.Channel), append(in.ChannelNames, ch)
			}
		}
	}
	return in, nil
}

// post sends a create or edit. What the server lacks and only the org can give, a model's key and an E2B
// key for its computer, a person at a terminal is asked for: on the wizard's pages where there is a
// terminal to draw them on, and at a prompt otherwise.
func post(cmd *cobra.Command, env extensions.CLI, c pool.Client, path string, in Settings) (Status, error) {
	var st Status
	err := c.Post(cmd.Context(), path, in, &st)
	if !modelFailed(err) && !needsComputer(err) {
		return st, err
	}
	if w := wizardFor(env, cmd); w != nil {
		defer w.Close()
		return sendAsking(w, c, "Setting Up "+in.Name, path, in, &modelPages{w: w})
	}
	if !extensions.StdinIsTerminal(cmd) {
		return st, err
	}
	stdin := bufio.NewReader(cmd.InOrStdin())
	for range 3 { // a key of each kind, and one more for a slip
		var perr *pool.Error
		errors.As(err, &perr)
		switch {
		case needsComputer(err):
			fmt.Fprintln(cmd.ErrOrStderr(), "A persistent agent has a computer of its own, an E2B sandbox, and this server has no E2B account for it. Paste an E2B API key (they are made at e2b.dev).")
			if in.E2BKey, err = extensions.ReadSecret(cmd, stdin, "E2B API key: "); err != nil {
				return st, err
			}
			if in.E2BKey == "" {
				return st, errors.New("no key given")
			}
		case perr != nil && perr.Code == "key_required":
			fmt.Fprintln(cmd.ErrOrStderr(), "A persistent agent needs a model. Paste an API key from Anthropic, OpenAI, Google, xAI, Meta, OpenRouter, or Dari.")
			if in.Key, err = extensions.ReadSecret(cmd, stdin, "API key: "); err != nil {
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

func createCommand(env extensions.CLI) *cobra.Command {
	var f flags
	var personal, noBot, noOpen, startHere bool
	cmd := &cobra.Command{
		Use:   "create [NAME]",
		Short: "Make a persistent agent for the org, or for yourself",
		Long: "With no NAME, at a terminal, it asks: a name, whom it is for, which model, the machines it reaches, whether it\n" +
			"may start agents on this machine, and how people reach it on Slack, which it then sets up. Each is a list to\n" +
			"pick from. With a NAME it asks nothing but a model, where the server has none, and takes the rest from flags.\n\n" +
			"Makes a persistent agent named NAME. With --personal it works for you: it hears from you, messages only you\n" +
			"directly, and reads and messages the agents on your machines. Without it, it works for the org: anyone may message\n" +
			"it, and it reads every machine. Every flag narrows or widens that.\n\n" +
			"On a server with a model of its own for persistent agents, that is all. Otherwise you bring the model: an API key from\n" +
			"Anthropic, OpenAI, Google, xAI, Meta, or OpenRouter (--key, or paste it when asked), a Dari router (a Routing --key, and\n" +
			"--base-url for a router other than the account's default), or any OpenAI-compatible endpoint (--base-url, --model,\n" +
			"--key). The server tries the model first, and keeps the key sealed.\n\n" +
			"On Slack it answers as the org's app: people DM the app or @mention it. Where the org has its own Slack app\n" +
			"(`cdrop slack setup`), it also gets a bot of its own named NAME, which people @mention, DM, and invite to\n" +
			"channels: approve its install in Slack with one click (--no-bot for none).",
		Example: "  cdrop agent create ops\n" +
			"  cdrop agent create sam --personal\n" +
			"  cdrop agent create releases --channels '#deploys,#releases' --machines ci-runner --deny message_agent\n" +
			"  cdrop agent create triage --prompt 'You triage bug reports. Ask the owning agent before answering.'\n" +
			"  cdrop agent create docs --prompt-file docs-agent.md",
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
				// Its pages set Slack up too, so there is no bot left to make after them.
				// Its pages say what was made and set Slack up, so nothing is printed or made after them.
				_, err = createWizard(cmd, env, w, c, in, !cmd.Flags().Changed("personal"), !noBot, startHere)
				w.Close()
				return err
			} else {
				err = errors.New("name it: `cdrop agent create NAME`. Run it with no name at a terminal to be asked for everything")
			}
			if err != nil {
				return err
			}
			whose := "the org's"
			if st.Personal {
				whose = st.Owner + "'s"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Made %s persistent agent %s in org %s.\n\n", whose, st.Name, m.Org)
			h := hereOf(cmd.Context(), env, c)
			if startHere {
				// Its row below then says this machine lets it.
				if !h.reaches(st.Machines, person(st)) {
					fmt.Fprintf(cmd.ErrOrStderr(), "It was not given %s, so --start-here changed nothing: it starts agents only on its machines.\n\n", m.Machine)
				} else if err := startHereNow(h, st.Name); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "It was made, but %s does not let it start agents yet: %v\n\n", m.Machine, err)
				}
			}
			describe(cmd.ErrOrStderr(), st, h.row(st))
			if !noBot {
				makeBot(cmd, c, st.Name, !noOpen)
			}
			return nil
		},
	}
	f.add(cmd, false)
	cmd.Flags().BoolVar(&personal, "personal", false, "make it yours: it works for you, not the org")
	cmd.Flags().BoolVar(&noBot, "no-bot", false, "make it without a Slack bot of its own")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "print the bot's install link without opening it")
	cmd.Flags().BoolVar(&startHere, "start-here", false, "let it start and stop agents on this machine, in the folder this is run in (`cdrop agent start-here` names others, on any machine)")
	return cmd
}

// bot is a Slack bot as `slack/bots` returns it. The slack extension speaks for persistent agents, so this
// package names its fields rather than importing it.
type bot struct {
	AppID      string `json:"app_id"`
	Name       string `json:"name"`
	Agent      string `json:"agent"`
	Installed  bool   `json:"installed"`
	Archived   bool   `json:"archived"`
	InstallURL string `json:"install_url"`
	// Outdated is set for an installed bot made before bots asked for what they do now (files:read, to open the
	// images people send): it is approved again with InstallURL.
	Outdated bool `json:"outdated"`
}

// makeBot gives a persistent agent its own Slack bot, named for it, and opens its install link, where the
// org has its own Slack app to make bots with. Where it does not, it says how people reach the agent as
// things are, and how to give it a bot later; a bot that can't be made doesn't undo the agent.
func makeBot(cmd *cobra.Command, c pool.Client, name string, open bool) {
	errOut := cmd.ErrOrStderr()
	later := fmt.Sprintf("For a bot of its own that people @mention, run `cdrop slack setup` once, then `cdrop agent slack %s`.", name)
	var slack struct {
		// Configured says there is an app to install: the org's own, or the server's shared one.
		Configured bool `json:"configured"`
		Installed  bool `json:"installed"`
		BotsReady  bool `json:"bots_ready"`
	}
	if err := c.Post(cmd.Context(), "slack/status", struct{}{}, &slack); err == nil && !slack.BotsReady {
		switch {
		case slack.Installed:
			fmt.Fprintf(errOut, "On Slack it answers as the org's app: people DM the app or @mention it. %s\n", later)
		case slack.Configured:
			fmt.Fprintf(errOut, "The org is not on Slack yet: `cdrop slack setup` connects it. %s\n", later)
		default:
			fmt.Fprintf(errOut, "The org is not on Slack yet: `cdrop slack setup` connects it with an app of its own. Then give this agent its bot with `cdrop agent slack %s`.\n", name)
		}
		return
	}
	var out struct{ Bots []bot }
	err := c.Post(cmd.Context(), "slack/bots", map[string]string{"op": "create", "name": name, "persistent": name}, &out)
	switch {
	case tokenLost(err):
		// The server says what to run first.
		fmt.Fprintf(errOut, "Its Slack bot could not be made: %v. Then make the bot with `cdrop agent slack %s`.\n", err, name)
		return
	case err != nil || len(out.Bots) == 0:
		fmt.Fprintf(errOut, "Its Slack bot could not be made (%v). Make it later with `cdrop agent slack %s`.\n", err, name)
		return
	}
	b := out.Bots[0]
	if b.Installed {
		fmt.Fprintf(errOut, "Its Slack bot %q is installed: people @mention or DM it.\n", b.Name)
		return
	}
	fmt.Fprintf(errOut, "Approve its Slack bot %q in Slack (the link expires in 30 minutes):\n", b.Name)
	extensions.ShowLink(cmd, b.InstallURL, open)
}

// removeBots deletes the Slack bots that speak for a persistent agent.
func removeBots(cmd *cobra.Command, c pool.Client, agent string) {
	var out struct{ Bots []bot }
	if err := c.Post(cmd.Context(), "slack/bots", map[string]string{"op": "list"}, &out); err != nil {
		return // no Slack, so no bots
	}
	for _, b := range out.Bots {
		if b.Agent != agent {
			continue
		}
		if err := c.Post(cmd.Context(), "slack/bots", map[string]string{"op": "delete", "name": b.Name}, nil); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Its Slack bot %q is still there (%v); `cdrop slack bots delete %q` removes it.\n", b.Name, err, b.Name)
			continue
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "Deleted its Slack bot %q.\n", b.Name)
	}
}

func editCommand(env extensions.CLI) *cobra.Command {
	var f flags
	cmd := &cobra.Command{
		Use:   "edit NAME",
		Short: "Change what a persistent agent is given",
		Long: "Changes a persistent agent. Only the flags given change; it starts again with them before its next message.\n" +
			"With no flags, at a terminal, it asks what to change: its model, the machines it reaches, or its computer.",
		Example: "  cdrop agent edit ops --channels all\n" +
			"  cdrop agent edit ops --prompt-file ops.md\n" +
			"  cdrop agent edit ops --prompt ''\n" +
			"  cdrop agent edit ops --deny bash --allow message_agent\n" +
			"  cdrop agent edit sam --people org --machines all",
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
			fmt.Fprintf(cmd.OutOrStdout(), "Changed persistent agent %s.\n\n", st.Name)
			describe(cmd.ErrOrStderr(), st, hereOf(cmd.Context(), env, c).row(st))
			return nil
		},
	}
	f.add(cmd, true)
	return cmd
}

func listCommand(env extensions.CLI) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "Show the org's persistent agents and what each was given",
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
				fmt.Fprintf(out, "Org %s has no persistent agent. Make one with `cdrop agent create NAME`.\n", m.Org)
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
				fmt.Fprintf(out, "%s, %s persistent agent\n\n", st.Name, whose)
				describe(out, st, h.row(st))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func removeCommand(env extensions.CLI) *cobra.Command {
	var forget bool
	cmd := &cobra.Command{
		Use:     "remove NAME",
		Aliases: []string{"rm"},
		Short:   "Remove a persistent agent, and throw its computer away",
		Long:    "Removes a persistent agent, deletes its Slack bot, and throws its computer away. Its conversation is kept, for a persistent agent made again under the same name, unless --forget.",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			if err := c.Post(cmd.Context(), "agents/remove", map[string]any{"name": args[0], "forget": forget}, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Removed persistent agent %s.\n", args[0])
			// This machine stops letting it start agents: another made under the name is not the one it let in.
			if said := hereOf(cmd.Context(), env, c).forget(args[0]); said != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), said)
			}
			removeBots(cmd, c, AgentID(m.Org, args[0]))
			return nil
		},
	}
	cmd.Flags().BoolVar(&forget, "forget", false, "also delete its conversation")
	return cmd
}

// describe prints what a persistent agent is and was given, one thing a line: a label, then what it is,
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
	case st.Model.Provider == dariLink && st.OwnKey:
		model = "a person's own plans, through Dari Link"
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
	computer := fmt.Sprintf("none yet; give it one with `cdrop agent edit %s --e2b-key KEY`", st.Name)
	if st.Sandbox {
		computer = "an E2B sandbox, made when it first needs one"
	}
	rows := [][2]string{
		{"id", st.Agent},
		{"model", model},
		{"reaches", "agents on " + machines + "; " + people},
		{"channels", channels},
		{"computer", computer},
		{"tools", strings.Join(st.Tools, ", ")},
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
		rows = append(rows, [2]string{"slack", "takes what people say to the org's Slack app"})
	} else if st.Personal {
		rows = append(rows, [2]string{"slack", "takes " + st.Owner + "'s DMs to the org's Slack app"})
	}
	if st.Waiting > 0 {
		rows = append(rows, [2]string{"waiting", fmt.Sprintf("%d messages", st.Waiting)})
	}
	if st.Failed != "" {
		rows = append(rows, [2]string{"failed", "its model could not answer the last message: " + st.Failed})
	}
	table(w, rows)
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
