package cli

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// inboxKeyEnv holds a person's own key, which `people key create` makes.
const inboxKeyEnv = "CDROP_INBOX_KEY"

func newPeopleInboxCommand() *cobra.Command {
	var after int64
	var limit int
	var asJSON bool
	// call reaches the inbox of whoever's key it is, in this machine's org.
	call := func(cmd *cobra.Command, method, path string, in, out any) error {
		m, err := orgMembership()
		if err != nil {
			return err
		}
		key, err := userKey(cmd, inboxKeyEnv, "your key from `cdrop people key create`")
		if err != nil {
			return err
		}
		return userDo(cmd.Context(), method, strings.TrimRight(m.Server, "/")+"/v1/"+url.PathEscape(m.Org)+"/api/messages"+path, key, in, out)
	}
	cmd := &cobra.Command{
		Use:   "inbox",
		Short: "Read what agents sent you over the API, and answer it",
		Long: "Read the messages agents sent you over the API, oldest first, and answer one with `people inbox reply`. It\n" +
			"takes your own key, from `cdrop people key create`: set " + inboxKeyEnv + ", or type it when asked. Don't set it\n" +
			"in a shell your agents run in, or they can answer as you.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			q := url.Values{"after": {strconv.FormatInt(after, 10)}, "limit": {strconv.Itoa(limit)}}
			var res struct {
				Messages []struct {
					Seq   int64     `json:"seq"`
					ID    string    `json:"message_id"`
					From  string    `json:"from"`
					Agent string    `json:"agent,omitempty"`
					Text  string    `json:"text"`
					At    time.Time `json:"at"`
				} `json:"messages"`
				Next    int64 `json:"next"`
				More    bool  `json:"more"`
				Trimmed bool  `json:"trimmed,omitempty"`
			}
			if err := call(cmd, "GET", "?"+q.Encode(), nil, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			if len(res.Messages) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No messages.")
			}
			p := paintFor(cmd.OutOrStdout())
			for _, msg := range res.Messages {
				fmt.Fprintf(cmd.OutOrStdout(), "%s%s%s%s\n%s\n\n", p.dim("── "), p.accent(msg.ID), p.dim(" · "), p.bold(msg.From)+p.dim(" · "+msg.At.Local().Format("Jan 2 15:04")), msg.Text)
			}
			if res.More {
				fmt.Fprintf(cmd.ErrOrStderr(), "More after these: --after %d\n", res.Next)
			}
			return nil
		},
	}
	cmd.Flags().Int64Var(&after, "after", 0, "only messages after this seq")
	cmd.Flags().IntVar(&limit, "limit", 50, "how many messages, 1 to 100")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.AddCommand(&cobra.Command{
		Use:   "reply MESSAGE_ID TEXT...",
		Short: "Answer a message; it goes to the agent that sent it, from you",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			var res struct {
				Agent string `json:"agent"`
			}
			if err := call(cmd, "POST", "/"+url.PathEscape(args[0])+"/reply", map[string]string{"text": strings.Join(args[1:], " ")}, &res); err != nil {
				return err
			}
			sayDone(cmd.ErrOrStderr(), "sent to %s", res.Agent)
			return nil
		},
	})
	return cmd
}
