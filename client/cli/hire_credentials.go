package cli

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"contextdrop.dev/context-drop/mods/hires/hireapi"
)

// savedWord is what --key and --e2b-key take in place of a key, on `hire edit`, to put an agent on the saved
// one.
const savedWord = "saved"

// hireCredentialsCommand is `cdrop hire credentials`.
func hireCredentialsCommand(env hireEnv) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "credentials",
		Aliases: []string{"creds"},
		Short:   "Save what hires think and work with once, for every agent made after",
		Long: "Choose your subscription explicitly, or use organization keys saved with owner approval.\n\n" +
			"An agent holds no copy of a saved key: one saved again reaches every agent on it with its next message, and\n" +
			"one removed stops them until they are given another. `cdrop hire edit NAME --key saved` or `--e2b-key saved`\n" +
			"puts an agent that has a key of its own on the saved one. No key is shown once it is saved.\n\n" +
			"With no command it lists what is saved, and the agents on each.",
		Example: "  cdrop hire credentials\n" +
			"  cdrop hire credentials connect\n" +
			"  cdrop hire credentials set --org --e2b-key e2b_...\n" +
			"  cdrop hire credentials set --org --key sk-ant-...\n" +
			"  cdrop hire credentials remove e2b --org",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.client(cmd)
			if err != nil {
				return err
			}
			var out hireapi.Credentials
			if err := c.Post(cmd.Context(), "agents/credentials/list", struct{}{}, &out); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), out)
			}
			showCredentials(cmd.OutOrStdout(), m.Org, out)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	var f hireFlags
	var org bool
	set := &cobra.Command{
		Use:   "set",
		Short: "Save an organization model key, an E2B key, or both",
		Long: "Requires --org and owner approval. Saves a key for a model provider (--key, with --provider and optional --base-url; choose the model on each hire),\n" +
			"an E2B key for agents' computers (--e2b-key), or both. The server tries each first. A key saved again takes\n" +
			"the place of the one before it. An E2B key to another account moves the agents on it there: each gets a new\n" +
			"computer, and the one it had is thrown away. With no flags, at a terminal, it asks for each.",
		Example: "  cdrop hire credentials set --org --key sk-ant-...\n" +
			"  cdrop hire credentials set --org --e2b-key e2b_...\n" +
			"  cdrop hire credentials set --org --key dari_... --base-url https://routing.dari.dev/rtr_.../v1",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, m, err := env.client(cmd)
			if err != nil {
				return err
			}
			if !org {
				return errors.New("API keys are organization-wide; pass --org to save with owner approval")
			}
			in := hireapi.SaveCredentials{Org: true, Key: strings.TrimSpace(f.key), E2BKey: strings.TrimSpace(f.e2bKey),
				Model: hireapi.Model{Provider: f.provider, BaseURL: f.baseURL}}
			if in.Key == "" && in.E2BKey == "" {
				if !stdinIsTerminal(cmd) {
					return errors.New("give a key to save: --key for a model, --e2b-key for agents' computers")
				}
				stdin := bufio.NewReader(cmd.InOrStdin())
				fmt.Fprintln(cmd.ErrOrStderr(), "Paste each key to save, or press enter to leave it as it is.")
				if in.Key, err = readSecret(cmd, stdin, "Model API key (Anthropic, OpenAI, Google, xAI, Meta, OpenRouter, or Dari): "); err != nil {
					return err
				}
				if in.E2BKey, err = readSecret(cmd, stdin, "E2B API key (from e2b.dev): "); err != nil {
					return err
				}
				if in.Key == "" && in.E2BKey == "" {
					return errors.New("no key given")
				}
			}
			var out hireapi.Credentials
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
	fs.StringVar(&f.baseURL, "base-url", "", "an OpenAI-compatible endpoint the key is for; with a Dari key, the router's endpoint")
	fs.StringVar(&f.e2bKey, "e2b-key", "", "an E2B API key for agents' computers")
	fs.BoolVar(&org, "org", false, "save it as the org's, for the org's agents, which an owner approves")

	var removeOrg bool
	remove := &cobra.Command{
		Use:     "remove KIND",
		Aliases: []string{"rm"},
		Short:   "Take a saved credential away: a subscription, e2b, or a model provider",
		Long: "Takes one saved credential away, by its kind as `cdrop hire credentials` lists it: a subscription, such as\n" +
			"openai_codex, which is deleted from the server (you are not signed out at its provider); e2b; or a model\n" +
			"provider, such as anthropic, or dari for a Dari router's key. The agents on it get no answer until they are\n" +
			"given another, and say why. Removing the E2B key throws away the computers of the agents on it, with what is\n" +
			"on them.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, m, err := env.client(cmd)
			if err != nil {
				return err
			}
			kind := strings.ToLower(strings.TrimSpace(args[0]))
			var out hireapi.Credentials
			if err := c.Post(cmd.Context(), "agents/credentials/remove", hireapi.RemoveCredentials{Org: removeOrg, Kind: kind}, &out); err != nil {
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
		Short: "Sign in to a plan you pay for, such as ChatGPT, for a hire",
		Long: "Signs you in to a subscription of your own, in place of an API key. It prints a link and a code: open the\n" +
			"link, type the code, and approve. The server keeps the sign-in, sealed, as one of your saved credentials, and\n" +
			"you select it with --provider when making a hire. Signing in again takes the place of the sign-in before.\n" +
			"`cdrop hire credentials remove KIND` deletes it from the server; it does not sign you out at the provider.\n\n" +
			"KIND is which subscription, as `cdrop hire credentials` lists the ones this server takes; it is asked for\n" +
			"where there is more than one.",
		Example: "  cdrop hire credentials connect\n" +
			"  cdrop hire credentials connect openai_codex",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.client(cmd)
			if err != nil {
				return err
			}
			var has hireapi.Credentials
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
			return errors.New("this server's agents can't think with a subscription of yours; save a key instead with `cdrop hire credentials set --org --key KEY`")
		},
	}
	connect.Flags().BoolVar(&printOnly, "print", false, "print the link instead of opening it")

	cmd.AddCommand(set, remove, connect)
	return cmd
}

// subKindAsked is the kind of subscription to sign in to: the one named, the only one there is, or at a
// terminal the one chosen.
func subKindAsked(cmd *cobra.Command, kinds []hireapi.SubKind, args []string) (string, error) {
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
	case !stdinIsTerminal(cmd):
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

// startSignIn starts a sign-in to a kind of subscription: where the person goes, and the code they type there.
func startSignIn(ctx context.Context, c agentapi.Client, kind string) (hireapi.SubConnect, error) {
	var start hireapi.SubConnect
	err := c.Post(ctx, "agents/credentials/connect", hireapi.SubAsk{Kind: kind}, &start)
	return start, err
}

// awaitSignIn waits until the person has approved a sign-in, or it runs out. still is told, once, that the
// provider could not be asked, which says nothing of the sign-in.
func awaitSignIn(ctx context.Context, c agentapi.Client, kind string, start hireapi.SubConnect, still func(why string)) (hireapi.SubFinished, error) {
	wait, told := start.Interval, false
	for {
		select {
		case <-ctx.Done():
			return hireapi.SubFinished{}, ctx.Err()
		case <-time.After(time.Duration(max(wait, 1)) * subTick):
		}
		var out hireapi.SubFinished
		err := c.Post(ctx, "agents/credentials/connect/finish", hireapi.SubAsk{Kind: kind, Attempt: start.Attempt}, &out)
		var perr *agentapi.Error
		switch {
		case errors.As(err, &perr) && perr.Code == "provider" && time.Now().Before(start.Expires):
			// The provider could not be asked just now: it is asked again.
			if !told {
				still(sentenceCase(perr.Message) + ". Still waiting…")
				told = true
			}
		case err != nil:
			return hireapi.SubFinished{}, err
		case out.Status == "connected":
			return out, nil
		default:
			wait = out.RetryAfter
		}
	}
}

// signIn signs the person in to a kind of subscription: it shows where to go and the code to type there, and
// waits until they have, or the sign-in runs out.
func signIn(cmd *cobra.Command, c agentapi.Client, kind string, printOnly bool) error {
	start, err := startSignIn(cmd.Context(), c, kind)
	if err != nil {
		return err
	}
	errs := cmd.ErrOrStderr()
	fmt.Fprintf(errs, "Sign in to %s:\n\n  1. Open %s\n  2. Enter the code %s\n\n", start.Name, start.URL, start.Code)
	if !printOnly && openBrowser(start.URL) == nil {
		fmt.Fprintln(errs, "Opened it in your browser.")
	}
	fmt.Fprintln(errs, "Waiting for you to approve…")
	out, err := awaitSignIn(cmd.Context(), c, kind, start, func(why string) { fmt.Fprintln(errs, why) })
	if err != nil {
		return err
	}
	who := ""
	if out.Account != "" {
		who = " as " + out.Account
	}
	fmt.Fprintf(errs, "Connected %s%s. `cdrop hire create NAME` takes it from here.\n", cmp.Or(out.Name, start.Name), who)
	return nil
}

// sentenceCase starts a message with a capital, as a line of its own does.
func sentenceCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// showCredentials prints what is saved, the asker's own and then the org's: what each is, and the agents on it.
func showCredentials(w io.Writer, org string, c hireapi.Credentials) {
	section := func(title string, items []hireapi.SavedItem, none string, personal bool) {
		fmt.Fprintln(w, title)
		if len(items) == 0 {
			fmt.Fprintf(w, "  %s\n", none)
			return
		}
		for _, i := range items {
			if personal && !i.Subscription {
				fmt.Fprintf(w, "  Private key (remove only): %s\n", savedLine(i))
				continue
			}
			fmt.Fprintf(w, "  %s\n", savedLine(i))
		}
	}
	if c.Mine != nil {
		none := "nothing saved"
		if len(c.Subscriptions) > 0 {
			none += "; sign in to a plan you pay for with `cdrop hire credentials connect`"
		}
		section(cmp.Or(c.Name, "You"), *c.Mine, none, true)
		fmt.Fprintln(w)
	}
	section("Org "+org, c.Org, "nothing saved; an owner saves a key with `cdrop hire credentials set --org`", false)
}

// savedLine is one saved credential in a line: what it is and the agents on it.
func savedLine(i hireapi.SavedItem) string {
	var what string
	switch {
	case i.Subscription:
		what = fmt.Sprintf("%-9s your %s subscription", i.Kind, cmp.Or(i.Name, i.Kind))
		if i.Account != "" {
			what += ", " + i.Account
		}
		if i.Reconnect != "" {
			what += ": its sign-in ended, sign in again with `cdrop hire credentials connect " + i.Kind + "`"
		} else if i.Model != "" {
			what += ": " + i.Model
		}
	case i.Kind == hireapi.KindE2B:
		what = "e2b       an E2B key, for agents' computers"
	case i.BaseURL != "":
		what = fmt.Sprintf("%-9s API key at %s", i.Kind, i.BaseURL)
	default:
		what = fmt.Sprintf("%-9s API key", i.Kind)
	}
	if i.Label != "" {
		what = i.Label + " — " + what
	}
	if i.ID != "" && i.ID != i.Kind {
		what += " [" + i.ID + "]"
	}
	if len(i.UsedBy) == 0 {
		return what + "  (no agent on it)"
	}
	return what + "  (" + strings.Join(i.UsedBy, ", ") + ")"
}

// Only approved organization keys can supply defaults. Plans must always be chosen.
func savedFor(c hireapi.Credentials) (model, computer string) {
	items := c.Org
	var last *hireapi.SavedItem
	for n := range items {
		i := &items[n]
		if i.Subscription || (i.ID != "" && i.ID != i.Kind) {
			continue
		}
		if i.Kind == hireapi.KindE2B {
			computer = "an E2B sandbox, on the org's saved E2B key"
			continue
		}
		if last == nil || i.At.After(last.At) {
			last = i
		}
	}
	if last != nil {
		model = last.Kind + " (the org's saved key)"
	}
	return model, computer
}

// savedCredentials asks the server what is saved, for the wizard: nothing where it could not say.
func savedCredentials(cmd *cobra.Command, c agentapi.Client) hireapi.Credentials {
	var out hireapi.Credentials
	_ = c.Post(cmd.Context(), "agents/credentials/list", struct{}{}, &out)
	return out
}
