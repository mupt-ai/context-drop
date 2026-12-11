package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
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
			"stops them like any agent: `cdrop start devin --name NAME --prompt \"...\"` prints its ID (dv-...), and\n" +
			"`cdrop send dv-... \"...\"` messages it. Each session uses ACUs on the Devin org.\n\n" +
			"With the Devin CLI installed and signed in (`devin auth login`) that is all it needs: it talks to Devin's cloud\n" +
			"through `devin acp --cloud`, as you, and no key reaches Context Drop. `cdrop devin login` keeps an API key\n" +
			"instead, which is used first when there is one.",
	}
	cmd.AddCommand(newDevinLoginCommand(), newDevinStatusCommand(), newDevinRelayCommand())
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
			fmt.Fprintf(cmd.OutOrStdout(), "Devin org %s is set up. Start a session with: cdrop start devin --name NAME --prompt \"...\"\n", org)
			return nil
		},
	}
	cmd.Flags().StringVar(&org, "org", "", "the Devin org ID (org-...)")
	return cmd
}

func newDevinStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Say how Devin sessions are reached, and check that it works",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := localhome.Root()
			if err != nil {
				return err
			}
			creds, err := devin.LoadCredentials(home, os.Getenv)
			if err == nil {
				if err := devin.New(creds).Check(cmd.Context()); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Devin org %s: the API key works.\n", creds.OrgID)
				return nil
			}
			if !errors.Is(err, devin.ErrNoCredentials) {
				return err
			}
			env, err := newEnv()
			if err != nil {
				return err
			}
			bin, ok := env.DevinCLI()
			if !ok {
				return devin.ErrNoCredentials
			}
			if _, err := (&devin.CLI{Bin: bin}).Statuses(cmd.Context(), nil); err != nil {
				return fmt.Errorf("the Devin CLI (%s) could not reach Devin's cloud; sign in with `devin auth login`: %w", bin, err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "No API key set up; sessions go through the Devin CLI (%s) and its login, and it reaches Devin's cloud.\n", bin)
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

func newDevinRelayCommand() *cobra.Command {
	var once bool
	cmd := &cobra.Command{
		Use:   "relay [--once]",
		Short: "Carry Devin's answers back to the agents that asked",
		Long: "A Devin session runs in the cloud with no cdrop, so it cannot message anyone. The daemon follows the sessions\n" +
			"this machine started or was written to by an agent, and when Devin finishes a turn it sends what Devin said\n" +
			"to that agent as a message. `relay` does the same in the foreground, for a machine with no daemon: --once\n" +
			"makes one pass and exits.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, _, err := joined()
			if err != nil {
				return err
			}
			relay := &agents.DevinRelay{NewEnv: newEnv, Deliver: deliverFromDevin(m), Machine: m.Machine}
			if once {
				// A session's answer is relayed when it is found done twice, so a lagging status cannot cut it short.
				for i := range 2 {
					if i > 0 {
						select {
						case <-cmd.Context().Done():
							return cmd.Context().Err()
						case <-time.After(5 * time.Second):
						}
					}
					if err := relay.Pass(cmd.Context()); err != nil {
						return err
					}
				}
				return nil
			}
			relay.Run(cmd.Context())
			return nil
		},
	}
	cmd.Flags().BoolVar(&once, "once", false, "make one pass and exit")
	return cmd
}
