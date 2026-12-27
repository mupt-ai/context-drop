package cli

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

// apiKeyEnv holds a person's API key, as the API reference names it.
const apiKeyEnv = "CDROP_KEY"

func newApprovalsCommand() *cobra.Command {
	var asJSON bool
	// call reaches the approvals API with the person's key.
	call := func(cmd *cobra.Command, method, path string, in, out any) error {
		// The key goes to the server this machine's org is on, and never to one guessed at.
		m, err := orgMembership()
		if err != nil {
			return err
		}
		key, err := userKey(cmd, apiKeyEnv, "your API key with Can Approve (console, under API Keys)")
		if err != nil {
			return err
		}
		return userDo(cmd.Context(), method, strings.TrimRight(m.Server, "/")+path, key, in, out)
	}
	cmd := &cobra.Command{
		Use:   "approvals",
		Short: "List and answer the permission prompts your agents wait at",
		Long: "List the permission prompts agents on your machines are waiting at, and answer them with `approvals allow`\n" +
			"or `approvals deny`. Only you should answer these, so it takes your own API key, made with Can Approve in\n" +
			"the console under API Keys: set " + apiKeyEnv + ", or type it when asked. It goes to the server of the org this\n" +
			"machine is in. Agents run cdrop without asking, so\n" +
			"don't set it in a shell they run in.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var res struct {
				Approvals []struct {
					ID      string `json:"id"`
					Name    string `json:"name"`
					Harness string `json:"harness"`
					Machine string `json:"machine"`
					Prompt  string `json:"prompt"`
				} `json:"approvals"`
				Unavailable []struct {
					Machine string `json:"machine"`
					Message string `json:"message"`
				} `json:"unavailable"`
			}
			var raw json.RawMessage
			if err := call(cmd, "GET", "/v1/approvals", nil, &raw); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), raw)
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return err
			}
			for _, m := range res.Unavailable {
				sayFailed(cmd.ErrOrStderr(), "could not look on %s: %s", m.Machine, m.Message)
			}
			if len(res.Approvals) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No agent is waiting for an approval.")
			}
			p := paintFor(cmd.OutOrStdout())
			for _, a := range res.Approvals {
				fmt.Fprintf(cmd.OutOrStdout(), "%s  %s %s\n    %s\n\n", p.accent(a.ID), p.bold(a.Name), p.dim("("+a.Harness+" on "+a.Machine+")"),
					strings.ReplaceAll(strings.TrimSpace(a.Prompt), "\n", "\n    "))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	answer := func(cmd *cobra.Command, id, choice, reason string) error {
		var res struct {
			Status string `json:"status"`
		}
		in := map[string]string{"choice": choice}
		if reason != "" {
			in["reason"] = reason
		}
		if err := call(cmd, "POST", "/v1/approvals/"+url.PathEscape(id)+"/answer", in, &res); err != nil {
			return err
		}
		sayDone(cmd.OutOrStdout(), "%s %s", res.Status, id)
		return nil
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "allow ID",
		Short: "Let an agent do what it asked to",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return answer(cmd, args[0], "allow", "")
		},
	}, &cobra.Command{
		Use:   "deny ID [REASON...]",
		Short: "Refuse it, and say why",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return answer(cmd, args[0], "deny", strings.Join(args[1:], " "))
		},
	})
	return cmd
}
