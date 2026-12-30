package cli

import (
	"cmp"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"github.com/spf13/cobra"
)

// What people send each other in the org, from a terminal. A machine's credential is every agent's here, so it neither
// reads a person's messages nor answers them: these take the person's own key (see userKey).

// message is one message as the API tells it.
type message struct {
	ID      string `json:"id"`
	At      int64  `json:"at"`
	From    party  `json:"from"`
	To      party  `json:"to"`
	Text    string `json:"text"`
	Human   bool   `json:"human,omitempty"`
	ReplyTo string `json:"reply_to,omitempty"`
}

type party struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Kind string `json:"kind,omitempty"`
}

// maxMessages is how many messages one call returns.
const maxMessages = 60

// readMessages prints the person's messages that query picks, with their IDs, and returns the last one's.
func readMessages(cmd *cobra.Command, call personCall, query url.Values, asJSON bool) (last string, err error) {
	var page struct {
		Messages []message `json:"messages"`
		More     bool      `json:"more"`
	}
	if err := call("GET", "/v1/messages?"+query.Encode(), nil, &page); err != nil {
		return "", err
	}
	if n := len(page.Messages); n > 0 {
		last = page.Messages[n-1].ID
	}
	if page.More {
		defer fmt.Fprintln(cmd.ErrOrStderr(), "There are more.")
	}
	if asJSON {
		return last, writeJSONList(cmd.OutOrStdout(), page.Messages)
	}
	if last == "" {
		fmt.Fprintln(cmd.OutOrStdout(), "No messages.")
	}
	for _, m := range page.Messages {
		printMessage(cmd.OutOrStdout(), m)
	}
	return last, nil
}

func printMessage(w io.Writer, m message) {
	plain(&m.ID, &m.Text, &m.From.ID, &m.From.Name, &m.From.Kind)
	p, about := paintFor(w), time.UnixMilli(m.At).Local().Format("Jan 2 15:04")
	if !m.Human { // whose sender may be named like a person
		about = cmp.Or(m.From.Kind, "not a person") + ", " + about
	}
	fmt.Fprintf(w, "%s %s\n%s\n%s\n\n", p.bold(cmp.Or(m.From.Name, m.From.ID)), p.dim("("+about+")"), m.Text, p.dim(m.ID))
}

func newInboxCommand() *cobra.Command {
	var asJSON, done bool
	cmd := &cobra.Command{
		Use:   "inbox",
		Short: "Read the messages sent to you",
		Long: "Print the messages sent to you that you have not read, oldest first, each with its ID for `cdrop reply`. They wait\n" +
			"here however you are notified of them. --read says you have read the ones it prints.\n\n" +
			"These are yours, not this machine's, whose agents run cdrop too, so it takes your own API key from the console:\n" +
			"set " + apiKeyEnv + ", or type it when asked.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			call, err := asPerson(cmd, "Read")
			if err != nil {
				return err
			}
			last, err := readMessages(cmd, call, url.Values{"to": {"me"}}, asJSON)
			if err != nil || last == "" || !done {
				return err
			}
			return call("GET", "/v1/messages?to=me&limit=1&after="+last, nil, &struct{}{})
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.Flags().BoolVar(&done, "read", false, "mark the messages it prints as read")
	return cmd
}

func newReplyCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "reply MESSAGE_ID TEXT...",
		Short: "Answer a message sent to you",
		Long: "Answer a message in your inbox, by the ID `cdrop inbox` prints: whoever sent it gets your words. Use - as TEXT to\n" +
			"read it from stdin. It takes your own API key, one that can Message: set " + apiKeyEnv + ", or type it when asked.",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			text, err := messageText(cmd, args[1:])
			if err != nil {
				return err
			}
			call, err := asPerson(cmd, "Message")
			if err != nil {
				return err
			}
			var sent agentapi.SendResponse
			if err := call("POST", "/v1/messages/"+url.PathEscape(args[0])+"/reply", map[string]string{"text": text}, &sent); err != nil {
				return err
			}
			return saySent(cmd, "whoever sent it", sent)
		},
	}
}

// saySent says how a message to typed went, to each member it was for. Where it was posted, for a place, is printed.
func saySent(cmd *cobra.Command, typed string, sent agentapi.SendResponse) error {
	failed := 0
	for _, r := range sent.Results {
		plain(&r.ID)
		if agentapi.IsPersonID(r.ID) && len(sent.Results) == 1 {
			r.ID = typed
		}
		switch {
		case r.Error != nil:
			sayFailed(cmd.ErrOrStderr(), "failed to send to %s: %s", r.ID, r.Error.Message)
			failed++
		case sent.Duplicate:
			sayDone(cmd.ErrOrStderr(), "already sent to %s", r.ID)
		case r.Reason != "":
			sayDone(cmd.ErrOrStderr(), "saved for %s: %s", r.ID, r.Reason)
		default:
			sayDone(cmd.ErrOrStderr(), "sent to %s via %s", r.ID, r.Via)
			if agentapi.IsPeopleTarget(r.ID) {
				fmt.Fprintln(cmd.OutOrStdout(), r.ID)
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d did not get the message", failed, len(sent.Results))
	}
	return nil
}

func newLinkCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "link",
		Short: "Choose how you are notified of messages",
		Long: "Print the page of the console where you choose how you are notified of messages to you: in a browser, through an extension, or\n" +
			"by an app of your own. Only you do, signed in there: an agent here cannot have your messages sent to itself.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := orgMembership()
			if err != nil {
				return err
			}
			var out struct {
				Open string `json:"open"`
			}
			if err := (agentapi.Client{Membership: m}).Post(cmd.Context(), "links", struct{}{}, &out); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), out.Open)
			return nil
		},
	}
}

func newGroupCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "group",
		Short: "List the org's groups",
		Long: "A group is a name for several people and agents: `cdrop send NAME MESSAGE` sends to each of them. People make and\n" +
			"change them in the console, or with their API key.",
	}
	var asJSON bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List the org's groups and who is in each",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := orgMembership()
			if err != nil {
				return err
			}
			return orgList(cmd, m, agentapi.ListQuery{Selector: agentapi.Selector{Kind: agentapi.KindGroup}}, asJSON)
		},
	}
	list.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.AddCommand(list)
	return cmd
}

// yourMessagesWith prints what the person and a member said to each other lately.
func yourMessagesWith(cmd *cobra.Command, name string, count int, asJSON bool) error {
	if count < 1 || count > maxMessages {
		count = maxMessages
	}
	call, err := asPerson(cmd, "Read")
	if err != nil {
		return err
	}
	_, err = readMessages(cmd, call, url.Values{"with": {name}, "limit": {strconv.Itoa(count)}}, asJSON)
	return err
}
