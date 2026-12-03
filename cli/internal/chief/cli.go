package chief

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// Command is `context-drop chief`.
func Command(env extensions.CLI) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "chief",
		Short: "Give the org, or yourself, a chief of staff: an agent that is always on, on the server",
		Long: "A chief of staff is an agent the org's server keeps running: a durable session (pi-durable) that remembers its\n" +
			"conversation. It reads and messages the org's agents, answers people on Slack, and can have a computer of its own\n" +
			"(an E2B sandbox) to run commands on. Make one for the org, or one that works only for you (--personal), and choose\n" +
			"what it is given: its machines, who it messages, its Slack channels, and its tools.\n\n" +
			"Once made it is an agent like any other: `context-drop list` shows it, `read` shows what it did, and\n" +
			"`context-drop send chief-NAME/pi-… \"…\"` messages it. People reach it by messaging the org's Slack app.",
	}
	cmd.AddCommand(createCommand(env), editCommand(env), listCommand(env), removeCommand(env))
	return cmd
}

// flags are the settings `create` and `edit` take.
type flags struct {
	key, provider, model, baseURL, e2bKey string
	machines, channels, allow, deny       []string
	people                                string
	front, sandbox                        bool
}

func (f *flags) add(cmd *cobra.Command, edit bool) {
	fs := cmd.Flags()
	fs.StringVar(&f.key, "key", "", "an API key for the model (default: the server's model, or asks)")
	fs.StringVar(&f.provider, "provider", "", "whose key it is: anthropic, openai, google, or openrouter (default: told from the key)")
	fs.StringVar(&f.model, "model", "", "the model (default: the provider's usual one)")
	fs.StringVar(&f.baseURL, "base-url", "", "an OpenAI-compatible endpoint to use instead of a provider; needs --model and --key")
	fs.StringSliceVar(&f.machines, "machines", nil, "machines whose agents it reads and messages: names, all, or mine (default: yours for --personal, else all)")
	fs.StringVar(&f.people, "people", "", "who it messages directly and hears from: owner (only you) or org (anyone) (default: owner for --personal, else org)")
	fs.StringSliceVar(&f.channels, "channels", nil, "Slack channels it posts in and reads: #names or IDs, all, or none (default: none; it still answers where it is messaged)")
	fs.StringSliceVar(&f.deny, "deny", nil, "tools to take away: "+strings.Join(Tools, ", "))
	if edit {
		fs.StringSliceVar(&f.allow, "allow", nil, "tools to give back")
	}
	fs.BoolVar(&f.front, "front", false, "take what people say to the org's Slack app (default: the org's first chief does)")
	fs.BoolVar(&f.sandbox, "sandbox", true, "give it a computer of its own, an E2B sandbox (--sandbox=false for none)")
	fs.StringVar(&f.e2bKey, "e2b-key", "", "an E2B API key for its computer (default: the server's)")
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
	if fs.Changed("sandbox") {
		in.Sandbox = &f.sandbox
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
					return in, fmt.Errorf("Slack channel %s: %w", ch, err)
				}
				in.Channels, in.ChannelNames = append(in.Channels, res.Channel), append(in.ChannelNames, ch)
			}
		}
	}
	return in, nil
}

// post sends a create or edit, asking for a model key when the server has none and a person is there.
func post(cmd *cobra.Command, c pool.Client, path string, in Settings) (Status, error) {
	var st Status
	err := c.Post(cmd.Context(), path, in, &st)
	var perr *pool.Error
	if errors.As(err, &perr) && perr.Code == "key_required" && extensions.StdinIsTerminal(cmd) {
		fmt.Fprintln(cmd.ErrOrStderr(), "A chief of staff needs a model. Paste an API key from Anthropic, OpenAI, Google, or OpenRouter.")
		if in.Key, err = extensions.ReadSecret(cmd, bufio.NewReader(cmd.InOrStdin()), "API key: "); err != nil {
			return st, err
		}
		if in.Key == "" {
			return st, errors.New("no key given")
		}
		err = c.Post(cmd.Context(), path, in, &st)
	}
	return st, err
}

func createCommand(env extensions.CLI) *cobra.Command {
	var f flags
	var personal bool
	cmd := &cobra.Command{
		Use:   "create NAME",
		Short: "Make a chief of staff for the org, or for yourself",
		Long: "Makes a chief of staff named NAME. With --personal it works for you: it hears from you, messages only you\n" +
			"directly, and reads and messages the agents on your machines. Without it, it works for the org: anyone may message\n" +
			"it, and it reads every machine. Every flag narrows or widens that.\n\n" +
			"On a server with a model of its own for chiefs, that is all. Otherwise you bring the model: an API key from\n" +
			"Anthropic, OpenAI, Google, or OpenRouter (--key, or paste it when asked), or any OpenAI-compatible endpoint\n" +
			"(--base-url, --model, --key). The server tries the model first, and keeps the key sealed.",
		Example: "  context-drop chief create ops\n" +
			"  context-drop chief create sam --personal\n" +
			"  context-drop chief create releases --channels '#deploys,#releases' --machines ci-runner --deny message_agent",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			in, err := f.settings(cmd, c, args[0])
			if err != nil {
				return err
			}
			in.Personal = personal
			st, err := post(cmd, c, "chief/create", in)
			if err != nil {
				return err
			}
			whose := "the org's"
			if st.Personal {
				whose = st.Owner + "'s"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Made %s chief of staff %s in org %s: %s, on %s.\n", whose, st.Name, m.Org, st.Agent, st.Model.Model)
			describe(cmd.ErrOrStderr(), st)
			return nil
		},
	}
	f.add(cmd, false)
	cmd.Flags().BoolVar(&personal, "personal", false, "make it yours: it works for you, not the org")
	return cmd
}

func editCommand(env extensions.CLI) *cobra.Command {
	var f flags
	cmd := &cobra.Command{
		Use:   "edit NAME",
		Short: "Change what a chief of staff is given",
		Long:  "Changes a chief of staff. Only the flags given change; it starts again with them before its next message.",
		Example: "  context-drop chief edit ops --channels all\n" +
			"  context-drop chief edit ops --deny bash --allow message_agent\n" +
			"  context-drop chief edit sam --people org --machines all",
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
			st, err := post(cmd, c, "chief/edit", in)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Changed chief of staff %s.\n", st.Name)
			describe(cmd.ErrOrStderr(), st)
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
		Short: "Show the org's chiefs of staff and what each was given",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var l List
			if err := c.Post(cmd.Context(), "chief/list", struct{}{}, &l); err != nil {
				return err
			}
			if asJSON {
				return env.JSON(cmd.OutOrStdout(), l)
			}
			out := cmd.OutOrStdout()
			switch {
			case !l.Available:
				fmt.Fprintf(out, "The server of org %s cannot run a chief of staff: it has no pi-durable.\n", m.Org)
				return nil
			case len(l.Chiefs) == 0:
				fmt.Fprintf(out, "Org %s has no chief of staff. Make one with `context-drop chief create NAME`.\n", m.Org)
				return nil
			}
			for i, st := range l.Chiefs {
				if i > 0 {
					fmt.Fprintln(out)
				}
				whose := "the org's"
				if st.Personal {
					whose = st.Owner + "'s"
				}
				fmt.Fprintf(out, "%s  %s  (%s, on %s %s)\n", st.Name, st.Agent, whose, st.Model.Provider, st.Model.Model)
				describe(out, st)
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
		Short:   "Remove a chief of staff, and throw its computer away",
		Long:    "Removes a chief of staff and throws its computer away. Its conversation is kept, for a chief made again under the same name, unless --forget.",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			if err := c.Post(cmd.Context(), "chief/remove", map[string]any{"name": args[0], "forget": forget}, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Removed chief of staff %s.\n", args[0])
			return nil
		},
	}
	cmd.Flags().BoolVar(&forget, "forget", false, "also delete its conversation")
	return cmd
}

// describe says what a chief was given, a line each.
func describe(w io.Writer, st Status) {
	machines := strings.Join(st.Machines, ", ")
	switch machines {
	case All:
		machines = "every machine"
	case "mine":
		machines = st.Owner + "'s machines"
	}
	people := "anyone in the org"
	if st.People == PeopleOwner {
		people = "only " + st.Owner
	}
	channels := strings.Join(st.Channels, ", ")
	if channels == "" {
		channels = "none of its own (it answers where it is messaged)"
	}
	computer := "none"
	if st.Sandbox {
		computer = "an E2B sandbox, made when it first needs one"
		if st.Box != "" {
			computer = "E2B sandbox " + st.Box
		}
	}
	fmt.Fprintf(w, "  agents on: %s\n  people:    %s\n  channels:  %s\n  computer:  %s\n  tools:     %s\n", machines, people, channels, computer, strings.Join(st.Tools, ", "))
	if len(st.Denied) > 0 {
		fmt.Fprintf(w, "  taken away: %s\n", strings.Join(st.Denied, ", "))
	}
	if st.Front {
		fmt.Fprintln(w, "  It takes what people say to the org's Slack app.")
	} else if st.Personal {
		fmt.Fprintf(w, "  It takes %s's DMs to the org's Slack app.\n", st.Owner)
	}
	if st.Waiting > 0 {
		fmt.Fprintf(w, "  %d messages are waiting on it.\n", st.Waiting)
	}
	if st.Failed != "" {
		fmt.Fprintf(w, "  Its model could not answer the last message: %s\n", st.Failed)
	}
}
