package hires

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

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
		Long: "Saved credentials are a plan you pay for, such as ChatGPT, keys for model providers, and an E2B key for agents'\n" +
			"computers.\n" +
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
		Short:   "Take a saved credential away: a subscription, e2b, or a model provider",
		Long: "Takes one saved credential away, by its kind as `cdrop hire credentials` lists it: a subscription, such as\n" +
			"openai_codex, which is deleted from the server (you are not signed out at its provider); dari-link for a\n" +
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
		Use:   "connect [KIND]",
		Short: "Sign in to a plan you pay for, such as ChatGPT, for the agents you make to think with",
		Long: "Signs you in to a subscription of your own, in place of an API key. It prints a link and a code: open the\n" +
			"link, type the code, and approve. The server keeps the sign-in, sealed, as one of your saved credentials, and\n" +
			"every agent you make after thinks with it. Signing in again takes the place of the sign-in before.\n" +
			"`cdrop hire credentials remove KIND` deletes it from the server; it does not sign you out at the provider.\n\n" +
			"KIND is which subscription, as `cdrop hire credentials` lists the ones this server takes; it is asked for\n" +
			"where there is more than one. On a server that takes none, this opens your saved credentials in the console,\n" +
			"to connect with Dari there.",
		Example: "  cdrop hire credentials connect\n" +
			"  cdrop hire credentials connect openai_codex",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.Client(cmd)
			if err != nil {
				return err
			}
			var has Credentials
			if err := c.Post(cmd.Context(), "agents/credentials/list", struct{}{}, &has); err != nil {
				return err
			}
			if len(has.Subscriptions) > 0 {
				kind, err := subKindAsked(cmd, has.Subscriptions, args)
				if err != nil {
					return err
				}
				return signIn(cmd, c, kind, printOnly)
			}
			if !has.Dari {
				return errors.New("this server's agents can't think with a subscription of yours; save a key instead with `cdrop hire credentials set --key KEY`")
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

// subKindAsked is the kind of subscription to sign in to: the one named, the only one there is, or at a
// terminal the one chosen.
func subKindAsked(cmd *cobra.Command, kinds []SubKind, args []string) (string, error) {
	ids := make([]string, len(kinds))
	for i, k := range kinds {
		ids[i] = k.ID
	}
	want := ""
	switch {
	case len(args) == 1:
		want = strings.ToLower(strings.TrimSpace(args[0]))
	case len(kinds) == 1:
		return kinds[0].ID, nil
	case !clikit.StdinIsTerminal(cmd):
		return "", fmt.Errorf("say which subscription to connect: %s", strings.Join(ids, ", "))
	default:
		for _, k := range kinds {
			fmt.Fprintf(cmd.ErrOrStderr(), "  %-18s %s\n", k.ID, k.Name)
		}
		fmt.Fprint(cmd.ErrOrStderr(), "Which subscription: ")
		line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
		if err != nil && line == "" {
			return "", err
		}
		want = strings.ToLower(strings.TrimSpace(line))
	}
	for _, k := range kinds {
		// By its kind, or by what it is called.
		if want == k.ID || want == strings.ToLower(k.Name) {
			return k.ID, nil
		}
	}
	return "", fmt.Errorf("this server takes no %q subscription: it takes %s", want, strings.Join(ids, ", "))
}

// subTick is the unit the provider's waits are counted in: a second, and less in a test.
var subTick = time.Second

// signIn signs the person in to a kind of subscription: it shows where to go and the code to type there, and
// waits until they have, or the sign-in runs out.
func signIn(cmd *cobra.Command, c pool.Client, kind string, printOnly bool) error {
	var start SubConnect
	if err := c.Post(cmd.Context(), "agents/credentials/connect", subAsk{Kind: kind}, &start); err != nil {
		return err
	}
	errs := cmd.ErrOrStderr()
	fmt.Fprintf(errs, "Sign in to %s:\n\n  1. Open %s\n  2. Enter the code %s\n\n", start.Name, start.URL, start.Code)
	if !printOnly && openLink(start.URL) == nil {
		fmt.Fprintln(errs, "Opened it in your browser.")
	}
	fmt.Fprintln(errs, "Waiting for you to approve…")
	wait, told := start.Interval, false
	for {
		select {
		case <-cmd.Context().Done():
			return cmd.Context().Err()
		case <-time.After(time.Duration(max(wait, 1)) * subTick):
		}
		var out SubFinished
		err := c.Post(cmd.Context(), "agents/credentials/connect/finish", subAsk{Kind: kind}, &out)
		var perr *pool.Error
		switch {
		case errors.As(err, &perr) && perr.Code == "provider" && time.Now().Before(start.Expires):
			// The provider could not be asked just now, which says nothing of the sign-in: it is asked again.
			if !told {
				fmt.Fprintln(errs, sentenceCase(perr.Message)+". Still waiting…")
				told = true
			}
		case err != nil:
			return err
		case out.Status == "connected":
			who := ""
			if out.Account != "" {
				who = " as " + out.Account
			}
			fmt.Fprintf(errs, "Connected %s%s. `cdrop hire create NAME` takes it from here.\n", firstOf(out.Name, start.Name), who)
			return nil
		default:
			wait = out.RetryAfter
		}
	}
}

// sentenceCase starts a message with a capital, as a line of its own does.
func sentenceCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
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
		switch {
		case len(c.Subscriptions) > 0:
			none += ", or sign in to a plan you pay for with `cdrop hire credentials connect`"
		case c.Dari:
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
	case i.Subscription:
		what = fmt.Sprintf("%-9s your %s subscription", i.Kind, firstOf(i.Name, i.Kind))
		if i.Account != "" {
			what += ", " + i.Account
		}
		if i.Reconnect != "" {
			what += ": its sign-in ended, sign in again with `cdrop hire credentials connect " + i.Kind + "`"
		} else if i.Model != "" {
			what += ": " + i.Model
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
		// As the server looks: a subscription that is signed in and serves a model, then a connection with Dari, then the key saved last.
		var sub, last *SavedItem
		link := false
		for n := range s.items {
			i := &s.items[n]
			switch {
			case i.Kind == KindE2B:
				if computer == "" {
					computer = "an E2B sandbox, on " + s.whose + " saved E2B key"
				}
			case i.Subscription:
				if i.Reconnect == "" && len(i.Models) > 0 && (sub == nil || i.At.After(sub.At)) {
					sub = i
				}
			case i.Kind == dariLink:
				link = c.Dari
			case last == nil || i.At.After(last.At):
				last = i
			}
		}
		switch {
		case model != "":
		case sub != nil:
			model = sub.Model + " (your " + firstOf(sub.Name, sub.Kind) + " subscription)"
		case link:
			model = "your plans, through your connection with Dari"
		case last != nil:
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
