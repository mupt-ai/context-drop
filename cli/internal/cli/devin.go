package cli

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"contextdrop.dev/context-drop/internal/devin"
	"contextdrop.dev/context-drop/internal/localhome"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// newDevinCommand sets up the key `cdrop start devin` starts sessions on Devin's cloud with.
func newDevinCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "devin",
		Short: "Reach sessions on Devin's cloud (prototype)",
		Long: "Context Drop starts sessions on Devin's cloud through Devin's API, and lists, reads, messages, and\n" +
			"stops them like any agent: `cdrop start devin --prompt \"...\"` prints its ID (dv-...), and\n" +
			"`cdrop send dv-... \"...\"` messages it. Each session uses ACUs on the Devin org.\n\n" +
			"`cdrop devin login` keeps the key it does that with.",
	}
	cmd.AddCommand(newDevinLoginCommand(), newDevinStatusCommand())
	return cmd
}

func newDevinLoginCommand() *cobra.Command {
	var org string
	cmd := &cobra.Command{
		Use:   "login --org ORG_ID",
		Short: "Keep the Devin key sessions start with",
		Long: "Asks for a Devin API key (cog_...) without showing it, checks it against the org, and keeps it\n" +
			"in ~/.context-drop/devin.json, readable by you only. The key is a service user's (Settings > Devin\n" +
			"API > Service users, role Member) or your personal access token. The org ID is shown at the top of\n" +
			"that page. DEVIN_API_KEY and DEVIN_ORG_ID, when set, come before the file.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			org = strings.TrimSpace(org)
			if org == "" {
				return fmt.Errorf("--org is required: the org ID at the top of Settings > Devin API")
			}
			key, err := readDevinKey(cmd)
			if err != nil {
				return err
			}
			if !strings.HasPrefix(key, "cog_") {
				return fmt.Errorf("that is not a v3 key: Devin's keys start with cog_ (legacy apk_ keys do not work with v3)")
			}
			home, err := localhome.Ensure()
			if err != nil {
				return err
			}
			creds := devin.Credentials{OrgID: org, APIKey: key, BaseURL: os.Getenv("DEVIN_API_URL")}
			if err := devin.New(creds).Check(cmd.Context()); err != nil {
				return fmt.Errorf("Devin did not take the key: %w", err)
			}
			if err := devin.SaveCredentials(home, creds); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Devin org %s is set up. Start a session with: cdrop start devin --prompt \"...\"\n", org)
			return nil
		},
	}
	cmd.Flags().StringVar(&org, "org", "", "the Devin org ID (org-...)")
	return cmd
}

func newDevinStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Say which Devin org sessions start in, and check its key",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := localhome.Root()
			if err != nil {
				return err
			}
			creds, err := devin.LoadCredentials(home, os.Getenv)
			if err != nil {
				return err
			}
			if err := devin.New(creds).Check(cmd.Context()); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Devin org %s: the key works.\n", creds.OrgID)
			return nil
		},
	}
}

// readDevinKey asks for the key, without echoing it when the input is a terminal.
func readDevinKey(cmd *cobra.Command) (string, error) {
	fmt.Fprint(cmd.ErrOrStderr(), "Devin API key: ")
	if f, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(cmd.ErrOrStderr())
		return strings.TrimSpace(string(b)), err
	}
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("no API key given")
	}
	return strings.TrimSpace(line), nil
}
