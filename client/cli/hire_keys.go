package cli

import (
	"cmp"
	"fmt"
	"strings"

	"contextdrop.dev/context-drop/core/hireapi"
	"github.com/spf13/cobra"
)

func hireAppCommand(env hireEnv) *cobra.Command {
	var on string
	var remove, noOpen bool
	cmd := &cobra.Command{
		Use:   "app NAME",
		Short: "Give a hire its own app where people message it, or approve the one it has",
		Long: "Gives a hire an app of its own, named for it, in each place the org's people message agents: there it is a bot\n" +
			"they mention, message and invite like a teammate. `create` makes one where it can, so this is for a hire that\n" +
			"has none, and for an app nobody approved yet or that asks to be approved again: it prints the link and opens it.\n\n" +
			"--remove deletes its apps. --on names one place, by its extension's name, when the org has several.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.client(cmd)
			if err != nil {
				return err
			}
			var out struct {
				Name string
				Apps []hireapi.HireApp
			}
			if err := c.Post(cmd.Context(), "agents/app", hireapi.AppRequest{Name: args[0], On: on, Remove: remove}, &out); err != nil {
				return err
			}
			name, said := cmp.Or(out.Name, args[0]), false
			for _, a := range out.Apps {
				said = true
				switch {
				case a.Failed != "":
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s.\n", a.Title, a.Failed)
				case a.Removed:
					fmt.Fprintf(cmd.OutOrStdout(), "Removed %s from %s.\n", a.Name, a.Title)
				case a.Name == "" && a.Setup != "":
					fmt.Fprintf(cmd.ErrOrStderr(), "%s can't make %s an app yet: run `%s` first.\n", a.Title, name, a.Setup)
				case a.Name == "":
					fmt.Fprintf(cmd.ErrOrStderr(), "%s can't make %s an app.\n", a.Title, name)
				case a.InstallURL == "":
					fmt.Fprintf(cmd.OutOrStdout(), "%s is installed on %s.\n", a.Name, a.Title)
				case a.Made:
					fmt.Fprintf(cmd.OutOrStdout(), "Made %s on %s.\n", a.Name, a.Title)
				}
			}
			if !said {
				fmt.Fprintf(cmd.OutOrStdout(), "%s has no app to remove.\n", name)
			}
			var pending []hireapi.StatusApp
			for _, a := range out.Apps {
				pending = append(pending, hireapi.StatusApp{Kind: a.Kind, Title: a.Title, Name: a.Name, InstallURL: a.InstallURL})
			}
			showPendingApps(cmd, pending, !noOpen)
			return nil
		},
	}
	cmd.Flags().StringVar(&on, "on", "", "only the place named, by its extension's name")
	cmd.Flags().BoolVar(&remove, "remove", false, "delete its apps instead")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "print app approval links without opening them in a browser")
	return cmd
}

// hireKeyCommand is `cdrop hire key`.
func hireKeyCommand(env hireEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "key",
		Short: "Make, list, and revoke the API keys apps message a hire with",
		Long: "An API key lets one app message one hire over the API and read its answers (see the docs' Agent API page).\n" +
			"The agent works on an app's message with the tools it was given, as on a Slack message, and answers it with message_app:\n" +
			"whoever holds the key can have the agent do anything you gave it.\n" +
			"Its conversation is one memory, shared by everyone who messages it: give a key only to an app you would trust with what\n" +
			"the agent knows. A key is shown once; keep it on a server, never in a browser or an app people download.",
	}
	var label string
	create := &cobra.Command{
		Use:   "create NAME --label LABEL",
		Short: "Make an API key for a hire, and print it once",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, m, err := env.client(cmd)
			if err != nil {
				return err
			}
			var k hireapi.KeyInfo
			if err := c.Post(cmd.Context(), "agents/keys/create", map[string]any{"name": args[0], "label": label}, &k); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Made API key %s (%s) for hire %s. It is shown this once; keep it on a server.\n", k.Label, k.ID, args[0])
			fmt.Fprintf(cmd.ErrOrStderr(), "Its app's messages have %s's tools: whoever holds it can have %s do anything you gave it.\n", args[0], args[0])
			fmt.Fprintf(cmd.ErrOrStderr(), "Apps send to %s/v1/%s/agents/%s/api/messages\n", strings.TrimRight(m.Server, "/"), m.Org, args[0])
			fmt.Fprintln(cmd.OutOrStdout(), k.Key)
			return nil
		},
	}
	create.Flags().StringVar(&label, "label", "", "what the app is called, like billing-app (required)")
	_ = create.MarkFlagRequired("label")
	var asJSON bool
	list := &cobra.Command{
		Use:   "list NAME",
		Short: "List a hire's API keys",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.client(cmd)
			if err != nil {
				return err
			}
			var res struct {
				Keys []hireapi.KeyInfo `json:"keys"`
			}
			if err := c.Post(cmd.Context(), "agents/keys/list", map[string]any{"name": args[0]}, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res.Keys)
			}
			if len(res.Keys) == 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s has no API keys (`cdrop hire key create %s --label APP`).\n", args[0], args[0])
				return nil
			}
			for _, k := range res.Keys {
				fmt.Fprintf(cmd.OutOrStdout(), "%s  %s  by %s, %s\n", k.ID, k.Label, cmp.Or(k.By, "?"), k.At.Local().Format("2006-01-02"))
			}
			return nil
		},
	}
	list.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	revoke := &cobra.Command{
		Use:   "revoke NAME KEY",
		Short: "Revoke an API key, by its ID or label: it stops working at once, and its conversations are deleted",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := env.client(cmd)
			if err != nil {
				return err
			}
			if err := c.Post(cmd.Context(), "agents/keys/revoke", map[string]any{"name": args[0], "id": args[1]}, nil); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Revoked API key %s of hire %s.\n", args[1], args[0])
			return nil
		},
	}
	cmd.AddCommand(create, list, revoke)
	return cmd
}
