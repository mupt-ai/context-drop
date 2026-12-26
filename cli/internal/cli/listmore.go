package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// listStatuses are what --status takes: an agent's statuses, as the API has them.
var listStatuses = []string{agents.StatusBlocked, agents.StatusWorking, agents.StatusIdle, agents.StatusUnknown, pool.StatusOffline}

func checkStatuses(statuses []string) error {
	for _, s := range statuses {
		if !slices.Contains(listStatuses, s) {
			return fmt.Errorf("--status is one or more of %s", strings.Join(listStatuses, ", "))
		}
	}
	return nil
}

// ownerID is the ID of the person --owner names: an ID, a name, an email, or me.
func ownerID(ctx context.Context, m pool.Membership, person string) (string, error) {
	people, err := orgPeople(ctx, m, pool.PeopleRequest{Person: person})
	if err != nil {
		return "", err
	}
	if len(people) != 1 {
		return "", fmt.Errorf("--owner names one person: `cdrop people` lists them")
	}
	return people[0].ID, nil
}

// listConversations is `list --conversations`: who has been writing to whom.
func listConversations(cmd *cobra.Command, search []string, since time.Duration, asJSON bool) error {
	m, err := orgMembership()
	if err != nil {
		return err
	}
	var in pool.ConversationsRequest
	if since > 0 {
		in.Since = time.Now().Add(-since).UnixMilli()
	}
	var res pool.ConversationsResult
	err = (pool.Client{Membership: m}).Post(cmd.Context(), "conversations", in, &res)
	if errors.Is(err, pool.ErrUnsupported) {
		return errors.New("the org's server is too old for --conversations: update it")
	}
	if err != nil {
		return err
	}
	// Every word is in one of the two agents' IDs.
	list := slices.DeleteFunc(res.Conversations, func(c pool.Conversation) bool {
		ids := strings.ToLower(c.Agents[0] + " " + c.Agents[1])
		return slices.ContainsFunc(search, func(word string) bool { return !strings.Contains(ids, strings.ToLower(word)) })
	})
	if asJSON {
		if list == nil {
			list = []pool.Conversation{}
		}
		return writeJSON(cmd.OutOrStdout(), list)
	}
	if len(list) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No agents have written to each other.")
		return nil
	}
	t := newTable(cmd.OutOrStdout(), "AGENT", "AGENT", "MESSAGES", "LAST")
	for _, c := range list {
		last, _ := time.Parse(time.RFC3339, c.LastAt)
		t.row(c.Agents[0], c.Agents[1], fmt.Sprint(c.Messages), ago(last))
	}
	return t.flush()
}
