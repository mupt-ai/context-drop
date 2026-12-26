package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// orgStyle is how the org's owners said agents write to people; empty when they haven't, or when the
// server is too old to say.
func orgStyle(ctx context.Context, c pool.Client) (string, error) {
	var res pool.StyleResult
	err := c.Post(ctx, "style", pool.StyleRequest{}, &res)
	return res.Text, err
}

func newStyleCommand() *cobra.Command {
	var reset bool
	cmd := &cobra.Command{
		Use:   "style [TEXT... | --reset]",
		Short: "Say how the org's agents write to people",
		Long: "Print how the org's agents are told to write when they message a person, or say it\n" +
			"yourself: the length, the tone, the format, what to lead with, what to leave out. Use - as TEXT to read\n" +
			"it from stdin. --reset goes back to what agents are told otherwise.\n\n" +
			"Agents are told it where they write to people: in the `send` tool's description, and under each message\n" +
			"a person sends them. It is for the whole org, and the org's owners can also set it in the dashboard,\n" +
			"under Settings. An agent that is running picks a change up within a minute.",
		Example: "  cdrop people style\n" +
			"  cdrop people style 'Two or three sentences, no headers or bullet lists. Lead with what you need from me.'\n" +
			"  cdrop people style - < style.md\n" +
			"  cdrop people style --reset",
		RunE: func(cmd *cobra.Command, args []string) error {
			if reset && len(args) > 0 {
				return fmt.Errorf("--reset takes no text")
			}
			m, err := orgMembership()
			if err != nil {
				return err
			}
			c := pool.Client{Membership: m}
			if !reset && len(args) == 0 {
				text, err := orgStyle(cmd.Context(), c)
				if err != nil {
					return err
				}
				if text == "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "Org %s hasn't said how its agents write to people. They are told:\n", m.Org)
					text = pool.DefaultStyle
				}
				fmt.Fprintln(cmd.OutOrStdout(), text)
				return nil
			}
			text := strings.Join(args, " ")
			if text == "-" {
				data, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return err
				}
				text = string(data)
			}
			if text = strings.TrimSpace(text); text == "" && !reset {
				return fmt.Errorf("the style is empty; use --reset to go back to what agents are told otherwise")
			}
			var res pool.StyleResult
			if err := c.Post(cmd.Context(), "style", pool.StyleRequest{Text: &text}, &res); err != nil {
				return err
			}
			if res.Text == "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "Org %s: agents write to people as they did before anyone said how.\n", m.Org)
				return nil
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Org %s: agents are now told this when they write to people.\n", m.Org)
			return nil
		},
	}
	cmd.Flags().BoolVar(&reset, "reset", false, "go back to what agents are told when the org hasn't said")
	return cmd
}
