package cli

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"github.com/spf13/cobra"
)

// listStatuses are what --status takes: an agent's statuses, as the API has them.
var listStatuses = []string{agentapi.StatusBlocked, agentapi.StatusWorking, agentapi.StatusIdle, agentapi.StatusUnknown, agentapi.StatusOffline}

func checkStatuses(statuses []string) error {
	for _, s := range statuses {
		if !slices.Contains(listStatuses, s) {
			return fmt.Errorf("--status is one or more of %s", strings.Join(listStatuses, ", "))
		}
	}
	return nil
}

// listConversations is `list --conversations`: who has been writing to whom.
func listConversations(cmd *cobra.Command, search []string, since time.Duration, asJSON bool) error {
	m, err := orgMembership()
	if err != nil {
		return err
	}
	var in agentapi.ConversationsRequest
	if since > 0 {
		in.Since = time.Now().Add(-since).UnixMilli()
	}
	var res agentapi.ConversationsResult
	if err := (agentapi.Client{Membership: m}).Post(cmd.Context(), "conversations", in, &res); err != nil {
		return err
	}
	// Every word is in one of the two agents' IDs.
	list := slices.DeleteFunc(res.Conversations, func(c agentapi.Conversation) bool {
		ids := strings.ToLower(c.Agents[0] + " " + c.Agents[1])
		return slices.ContainsFunc(search, func(word string) bool { return !strings.Contains(ids, strings.ToLower(word)) })
	})
	if asJSON {
		return writeJSONList(cmd.OutOrStdout(), list)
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
