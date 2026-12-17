package hires

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/clikit"
	"contextdrop.dev/context-drop/internal/pool"
)

// savedWord is what --key and --e2b-key take in place of a key, on `hire edit`, to put an agent on the saved
// one.
const savedWord = "saved"

// credentialsCommand is `cdrop hire credentials`.
func credentialsCommand(env clikit.CLI) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "credentials",
		Aliases: []string{"creds"},
		Short:   "Save what hires think and work with once, for every agent made after",
		Long: "Saved credentials are a connection with Dari, keys for model providers, and an E2B key for agents' computers.\n" +
			"You save your own, and an owner saves the org's (--org). An agent made with no key of its own takes what is\n" +
			"saved: the org's agent the org's first and then yours, and your own agent only yours. So once they are saved,\n" +
			"`cdrop hire create NAME` asks for nothing.\n\n" +
			"An agent holds no copy of a saved key: one saved again reaches every agent on it with its next message, and\n" +
			"one removed stops them until they are given another. `cdrop hire edit NAME --key saved` or `--e2b-key saved`\n" +
			"puts an agent that has a key of its own on the saved one. No key is shown once it is saved.\n\n" +
			"With no command it lists what is saved, and the agents on each.",
		Example: "  cdrop hire credentials\n" +
			"  cdrop hire credentials connect\n" +
			"  cdrop hire credentials set --e2b-key e2b_...\n" +
			"  cdrop hire credentials set --key sk-ant-... --org\n" +
			"  cdrop hire credentials remove e2b",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var out Credentials
			if err := c.Post(cmd.Context(), "agents/credentials/list", map[string]bool{"models": true}, &out); err != nil {
				return err
			}
			if asJSON {
				return env.JSON(cmd.OutOrStdout(), out)
			}
			showCredentials(cmd.OutOrStdout(), m.Org, out)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	var f flags
	var org bool
	set := &cobra.Command{
		Use:   "set",
		Short: "Save a model key, an E2B key, or both",
		Long: "Saves a key for a model provider (--key, with --provider, --model, and --base-url as `hire create` takes them),\n" +
			"an E2B key for agents' computers (--e2b-key), or both. The server tries each first. A key saved again takes\n" +
			"the place of the one before it. An E2B key to another account moves the agents on it there: each gets a new\n" +
			"computer, and the one it had is thrown away. With no flags, at a terminal, it asks for each.",
		Example: "  cdrop hire credentials set --key sk-ant-...\n" +
			"  cdrop hire credentials set --e2b-key e2b_... --org\n" +
			"  cdrop hire credentials set --key dari_... --base-url https://routing.dari.dev/rtr_.../v1",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			in := SaveCredentials{Org: org, Key: strings.TrimSpace(f.key), E2BKey: strings.TrimSpace(f.e2bKey),
				Model: Model{Provider: f.provider, Model: f.model, BaseURL: f.baseURL}}
			if in.Key == "" && in.E2BKey == "" {
				if !clikit.StdinIsTerminal(cmd) {
					return errors.New("give a key to save: --key for a model, --e2b-key for agents' computers")
				}
				stdin := bufio.NewReader(cmd.InOrStdin())
				fmt.Fprintln(cmd.ErrOrStderr(), "Paste each key to save, or press enter to leave it as it is.")
				if in.Key, err = clikit.ReadSecret(cmd, stdin, "Model API key (Anthropic, OpenAI, Google, xAI, Meta, OpenRouter, or Dari): "); err != nil {
					return err
				}
				if in.E2BKey, err = clikit.ReadSecret(cmd, stdin, "E2B API key (from e2b.dev): "); err != nil {
					return err
				}
				if in.Key == "" && in.E2BKey == "" {
					return errors.New("no key given")
				}
			}
			var out Credentials
			if err := c.Post(cmd.Context(), "agents/credentials/set", in, &out); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Saved. `cdrop hire create NAME` takes it from here.\n\n")
			showCredentials(cmd.OutOrStdout(), m.Org, out)
			return nil
		},
	}
	fs := set.Flags()
	fs.StringVar(&f.key, "key", "", "an API key for a model provider")
	fs.StringVar(&f.provider, "provider", "", "whose key it is: anthropic, openai, google, xai, meta, openrouter, or dari for a Dari router (default: told from the key)")
	fs.StringVar(&f.model, "model", "", "the model an agent on it starts with (default: the provider's usual one)")
	fs.StringVar(&f.baseURL, "base-url", "", "an OpenAI-compatible endpoint the key is for, which needs --model; with a Dari key, the router's endpoint")
	fs.StringVar(&f.e2bKey, "e2b-key", "", "an E2B API key for agents' computers")
	fs.BoolVar(&org, "org", false, "save it as the org's, for the org's agents, which an owner approves")

	var removeOrg bool
	remove := &cobra.Command{
		Use:     "remove KIND",
		Aliases: []string{"rm"},
		Short:   "Take a saved credential away: dari-link, e2b, or a model provider",
		Long: "Takes one saved credential away, by its kind as `cdrop hire credentials` lists it: dari-link for your\n" +
			"connection with Dari, which is ended at Dari too; e2b; or a model provider, such as anthropic, or dari for a\n" +
			"Dari router's key. The agents on it get no answer until they are given another, and say why. Removing the\n" +
			"E2B key throws away the computers of the agents on it, with what is on them.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, m, err := env.Client(cmd)
			if err != nil {
				return err
			}
			kind := strings.ToLower(strings.TrimSpace(args[0]))
			if kind == dari && !removeOrg {
				// dari is a Dari router's key where one is saved, as it is listed. With none, it is what people
				// call their connection.
				var has Credentials
				if err := c.Post(cmd.Context(), "agents/credentials/list", struct{}{}, &has); err == nil && has.Mine != nil && !hasKind(*has.Mine, dari) && hasKind(*has.Mine, dariLink) {
					kind = dariLink
				}
			}
			var out Credentials
			if err := c.Post(cmd.Context(), "agents/credentials/remove", RemoveCredentials{Org: removeOrg, Kind: kind}, &out); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Removed.\n\n")
			showCredentials(cmd.OutOrStdout(), m.Org, out)
			return nil
		},
	}
	remove.Flags().BoolVar(&removeOrg, "org", false, "take away one of the org's, which an owner approves")

	var printOnly bool
	connect := &cobra.Command{
		Use:   "connect",
		Short: "Connect with Dari, to share your own plans with the agents you make",
		Long: "Opens your saved credentials in the console, where Connect Subscription sends you to Dari, or to a gateway this\n" +
			"server's operator runs, to choose which of your plans, such as ChatGPT, to share with Context Drop. You approve\n" +
			"once: every agent you make after thinks with the same connection, and Manage, beside it, opens where you change\n" +
			"what it shares or end it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var has Credentials
			if err := c.Post(cmd.Context(), "agents/credentials/list", struct{}{}, &has); err != nil {
				return err
			}
			if !has.Dari {
				return errors.New("this server has no app at Dari, so its agents can't think with your plans; save a key instead with `cdrop hire credentials set --key KEY`")
			}
			link, err := c.WebLogin(cmd.Context())
			if err != nil {
				return err
			}
			// The page it opens on, once the link has signed the browser in.
			if u, err := url.Parse(link); err == nil && u.Fragment == "" {
				u.Fragment = "credentials"
				link = u.String()
			}
			if printOnly || openLink(link) != nil {
				fmt.Fprintln(cmd.OutOrStdout(), link)
				return nil
			}
			fmt.Fprintln(cmd.ErrOrStderr(), "Opened your saved credentials in the console: click Connect Subscription there. If nothing opened, use this link in the next couple of minutes:")
			fmt.Fprintln(cmd.OutOrStdout(), link)
			return nil
		},
	}
	connect.Flags().BoolVar(&printOnly, "print", false, "print the link instead of opening it")

	cmd.AddCommand(set, remove, connect)
	return cmd
}

func hasKind(items []SavedItem, kind string) bool {
	for _, i := range items {
		if i.Kind == kind {
			return true
		}
	}
	return false
}

// showCredentials prints what is saved, the asker's own and then the org's: what each is, and the agents on it.
func showCredentials(w io.Writer, org string, c Credentials) {
	section := func(title string, items []SavedItem, none string) {
		fmt.Fprintln(w, title)
		if len(items) == 0 {
			fmt.Fprintf(w, "  %s\n", none)
			return
		}
		for _, i := range items {
			fmt.Fprintf(w, "  %s\n", savedLine(i))
		}
	}
	if c.Mine != nil {
		none := "nothing saved; save a key with `cdrop hire credentials set`"
		if c.Dari {
			none += ", or connect with Dari with `cdrop hire credentials connect`"
		}
		section(firstOf(c.Name, "You"), *c.Mine, none)
		fmt.Fprintln(w)
	}
	section("Org "+org, c.Org, "nothing saved; an owner saves a key with `cdrop hire credentials set --org`")
}

// savedLine is one saved credential in a line: what it is, the model an agent on it starts with, and the
// agents on it.
func savedLine(i SavedItem) string {
	what := i.Kind
	switch {
	case i.Kind == dariLink:
		what = "dari-link your plans, through Dari Link"
		var names []string
		for _, m := range i.Models {
			names = append(names, firstOf(m.Name, m.ID))
		}
		switch {
		case i.Failed != "":
			what += ": " + i.Failed
		case i.Reconnect != "":
			what += ": connect again with `cdrop hire credentials connect`"
		case len(names) > 0:
			what += ": " + strings.Join(names, ", ")
		}
	case i.Kind == KindE2B:
		what = "e2b       an E2B key, for agents' computers"
	case i.BaseURL != "":
		what = fmt.Sprintf("%-9s %s at %s", i.Kind, i.Model, i.BaseURL)
	default:
		what = fmt.Sprintf("%-9s %s", i.Kind, i.Model)
	}
	if len(i.UsedBy) == 0 {
		return what + "  (no agent on it)"
	}
	return what + "  (" + strings.Join(i.UsedBy, ", ") + ")"
}

// savedFor is what a new agent would take from saved credentials, as the wizard says it: its model and where
// its computer runs, each empty where nothing saved serves it. personal is whether the agent is the asker's own.
func savedFor(c Credentials, personal bool) (model, computer string) {
	scopes := []struct {
		items []SavedItem
		whose string
	}{}
	if !personal {
		scopes = append(scopes, struct {
			items []SavedItem
			whose string
		}{c.Org, "the org's"})
	}
	if c.Mine != nil {
		scopes = append(scopes, struct {
			items []SavedItem
			whose string
		}{*c.Mine, "your"})
	}
	for _, s := range scopes {
		var last *SavedItem
		for n := range s.items {
			i := &s.items[n]
			switch {
			case i.Kind == KindE2B:
				if computer == "" {
					computer = "an E2B sandbox, on " + s.whose + " saved E2B key"
				}
			case model != "":
			case i.Kind == dariLink && c.Dari:
				model = "your plans, through your connection with Dari"
			case i.Kind != dariLink && (last == nil || i.At.After(last.At)):
				last = i
			}
		}
		if model == "" && last != nil {
			model = last.Model + " (" + last.Kind + ", " + s.whose + " saved key)"
		}
	}
	return model, computer
}

// saved asks the server what is saved, for the wizard. A server from before credentials were saved has none.
func saved(cmd *cobra.Command, c pool.Client) Credentials {
	var out Credentials
	_ = c.Post(cmd.Context(), "agents/credentials/list", struct{}{}, &out)
	return out
}
