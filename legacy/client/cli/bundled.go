package cli

import (
	"context"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/bundled"
	"contextdrop.dev/context-drop/legacy/client/agents"
	"github.com/spf13/cobra"
)

func communications() bundled.Host {
	return bundled.Host{
		WaitEvery:         orgWaitEvery,
		OrgList:           orgList,
		ListConversations: listConversations,
		CheckStatuses:     checkStatuses,
		SearchWords:       searchWords,
		PrintWarnings:     printWarnings,
		Where:             where,
		ErrListTooLong:    errListTooLong,
		PrintSessions:     printSessions,
		YourMessagesWith:  yourMessagesWith,
		WriteMessages:     writeJSONList[agents.Message],
		Events: func(cmd *cobra.Command, target string, count int, full, follow, asJSON bool) error {
			id, read, err := agentEvents(cmd.Context(), target)
			if err != nil {
				return err
			}
			return printEvents(cmd.Context(), cmd.OutOrStdout(), id, read, count, full, follow, asJSON)
		},
		OrgRead: orgRead,

		OrgID:           orgID,
		OrgMembership:   orgMembership,
		Joined:          joined,
		WithFiles:       withFiles,
		Discover:        discover,
		SelfPID:         selfPID,
		PriorMatches:    priorMatches,
		SayFailed:       sayFailed,
		SayDone:         sayDone,
		NewEnv:          newEnv,
		PrintEntries:    printEntries,
		PrintReadHeader: printReadHeader,

		CallerAgent: callerAgent,

		WriteJSON: writeJSON,
		Plain:     plain,
		SaySent:   saySent,
		OrgClient: orgClient,

		OnThisMachine: onThisMachine,
		Mine:          mine,
		ErrNoGroup:    errNoGroup,
		KeyEnv:        apiKeyEnv,
		AsPerson: func(cmd *cobra.Command, can string) (func(string, string, any, any) error, error) {
			return asPerson(cmd, can)
		},
		ReportSent: func(ctx context.Context, me agents.Session, kind, text, answer string, out []bundled.Outcome) {
			to := make([]sentTo, len(out))
			for i, r := range out {
				to[i] = sentTo{r.Session, r.Via, r.At, r.Err}
			}
			reportSent(ctx, me, kind, text, answer, to)
		},
		Filters: func(cmd *cobra.Command, verb string) bundled.Filters {
			var f sessionFilter
			var o orgFlags
			f.register(cmd, verb)
			o.register(cmd, verb)
			return bundled.Filters{
				Machine: func() string { return o.machine },
				Cwd:     func() string { return o.cwd },
				Apply: func(ctx context.Context, env *agents.Env, sessions []agents.Session) []agents.Session {
					return f.apply(ctx, env, sessions)
				},
				Set:      func() bool { return f.set() },
				Local:    func() bool { return o.local },
				OrgSet:   func() bool { return o.set() },
				Selector: func() (agentapi.Selector, error) { return o.selector(f) },
				Targets: func(ctx context.Context, e *agents.Env, i agents.Index) []agents.Session {
					return withoutSelf(ctx, e, i, topLevel(f.apply(ctx, e, i.Sessions)))
				},
			}
		},
	}
}
