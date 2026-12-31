package cli

import (
	"cmp"
	"fmt"

	"contextdrop.dev/context-drop/mods/hires/hireapi"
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
