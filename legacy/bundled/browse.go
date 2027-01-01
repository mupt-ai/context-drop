package bundled

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
	"contextdrop.dev/context-drop/legacy/client/local"
	"github.com/spf13/cobra"
)

func (h Host) newListCommand() *cobra.Command {
	var asJSON, topLevelOnly bool
	var startedBy string
	var filters Filters
	var all, conversations bool
	var statuses []string
	var owner string
	var since time.Duration
	cmd := &cobra.Command{
		GroupID: "agents", Use: "list [SEARCH...]",
		Aliases: []string{"ls"},
		Short:   "List the org's people, groups and hires, and every live agent",
		Long: "List every live Claude Code, Codex, Pi, OpenCode, and Antigravity session on this machine, including subagents.\n" +
			"IDs are deterministic: the same session always gets the same ID.\n\n" +
			"Sessions are found from their processes, wherever they run. WHERE shows the tmux, herdr, or rex pane a\n" +
			"session runs in, or the app (claude desktop, codex desktop, conductor, t3 code) hosting it; --in,\n" +
			"--session, --window, and --pane keep only the sessions in that place.\n\n" +
			"Once this machine is in an org (`cdrop setup`), list shows its people, groups and hires, by the name `send`\n" +
			"takes, and every agent the org's machines share, with IDs like <machine>/<session>, and every session on\n" +
			"this machine, shared or not; --machine and --cwd narrow it. A session here that the org cannot reach (the machine does not share it, or its daemon is not\n" +
			"connected) says `here only` under NETWORK: read, send, and ask reach it from this machine, and\n" +
			"`cdrop share` puts it on the network. --local shows only this machine's sessions, with their local\n" +
			"IDs and why each is on the network: `added` for the ones you put there with `cdrop share`, `folder`\n" +
			"or `all` where the machine shares them anyway, and `-` for the rest.\n\n" +
			"It lists the agents that are busy: blocked ones (waiting for an approval or an answer) first, then the\n" +
			"working, then the idle ones active in the last hour. --all lists the rest of the idle ones too, and in\n" +
			"an org the offline. SEARCH keeps the agents whose ID,\n" +
			"name, machine, directory, agent kind, or WHERE has every word in it, ignoring case. List prints at most\n" +
			"1000 agents: past that, search or filter for the ones you want.\n\n" +
			"--status keeps the agents in those statuses, and --owner a person and what is theirs (by name, or me), idle\n" +
			"and offline ones included.\n" +
			"--conversations lists who has been writing to whom in the org instead: pairs of agents, how many messages\n" +
			"and when the last was, never what was said. SEARCH then keeps the pairs whose IDs have every word.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("started-by") && (strings.TrimSpace(startedBy) == "" || startedBy == "me") {
				return fmt.Errorf("--started-by takes an explicit agent ID, hire name, or machine name")
			}
			if conversations {
				return h.ListConversations(cmd, h.SearchWords(args), since, asJSON)
			}
			if since != 0 {
				return fmt.Errorf("--since goes with --conversations")
			}
			if err := h.CheckStatuses(statuses); err != nil {
				return err
			}
			// Asking for a status or a person's agents asks for all of them, however long idle.
			view := agentapi.View{All: all || len(statuses) > 0 || owner != "", Search: h.SearchWords(args), TopLevel: topLevelOnly}
			if !filters.Local() {
				m, isJoined, err := h.Joined()
				if err != nil {
					return err
				}
				if isJoined {
					sel, err := filters.Selector()
					if err != nil {
						return err
					}
					err = h.OrgList(cmd, m, agentapi.ListQuery{Selector: sel, View: view, StartedBy: startedBy, Statuses: statuses, Owner: owner}, asJSON)
					if !errors.Is(err, agentapi.ErrLegacyRetired) || startedBy != "" || owner != "" || filters.Machine() != "" {
						return err
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "Showing local sessions only: %v\n", err)
				}
			}
			if startedBy != "" {
				return fmt.Errorf("--started-by requires an org connection and cannot be used with --local")
			}
			if owner != "" {
				return fmt.Errorf("--owner requires an org connection and cannot be used with --local")
			}
			if filters.Machine() != "" {
				return fmt.Errorf("--machine works across an org; this machine has not joined one, or --local was given")
			}
			env, _, idx, err := h.Discover(cmd.Context())
			if err != nil {
				return err
			}
			h.PrintWarnings(cmd.ErrOrStderr(), idx)
			agents.Locate(cmd.Context(), env, idx.Sessions)
			sessions := filters.Apply(cmd.Context(), env, idx.Sessions)
			if len(statuses) > 0 {
				sessions = slices.DeleteFunc(slices.Clone(sessions), func(s agents.Session) bool { return !slices.Contains(statuses, s.Status) })
			}
			if filters.Cwd() != "" {
				dir, err := filepath.Abs(filters.Cwd())
				if err != nil {
					return err
				}
				kept := sessions[:0]
				for _, s := range sessions {
					if (agentapi.Selector{Cwd: dir}).Matches(agentapi.Agent{Cwd: s.Cwd}) {
						kept = append(kept, s)
					}
				}
				sessions = kept
			}
			sessions, hidden := agentapi.Arrange(view, sessions, func(s agents.Session) agentapi.Row {
				r := agentapi.Row{ID: s.ID, Status: s.Status, Active: s.UpdatedAt, Text: []string{s.ID, s.Agent, s.Name, s.Title, s.Cwd, h.Where(s)}}
				if s.Subagent {
					r.Root = s.ParentID
				}
				return r
			})
			if len(sessions) > agentapi.ListCap {
				return h.ErrListTooLong(len(sessions))
			}
			return h.PrintSessions(cmd, sessions, hidden, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.Flags().StringVar(&startedBy, "started-by", "", "only list descendants of this agent ID, hire name, or machine in the org")
	cmd.Flags().BoolVar(&topLevelOnly, "top-level", false, "hide subagents")
	cmd.Flags().BoolVarP(&all, "all", "a", false, "also list idle agents, and offline ones in an org")
	cmd.Flags().StringSliceVar(&statuses, "status", nil, "only show agents in these statuses: blocked, working, idle, unknown, offline")
	cmd.Flags().StringVar(&owner, "owner", "", "only show this person and their agents, by name; me for whoever added this machine")
	cmd.Flags().BoolVar(&conversations, "conversations", false, "list who has been writing to whom instead")
	cmd.Flags().DurationVar(&since, "since", 0, "with --conversations, only messages this recent, such as 24h")
	filters = h.Filters(cmd, "only show")
	// --conversations is its own listing, of pairs: what picks among agents does not apply to it.
	for _, name := range []string{"all", "status", "owner", "started-by", "top-level", "agent", "in", "session", "window", "pane", "machine", "cwd", "local"} {
		cmd.MarkFlagsMutuallyExclusive("conversations", name)
	}
	return cmd
}

func (h Host) newReadCommand() *cobra.Command {
	var count int
	var asJSON, screen, allRuns bool
	var after string
	var full, follow bool
	cmd := &cobra.Command{
		GroupID: "agents", Use: "read TARGET",
		Short: "Print an agent's recent transcript, or your messages with a person",
		Long: "Print the agent's status and the last messages of its transcript, with the tool calls between them one\n" +
			"line each and the calls it is making now. --screen prints the last lines of the tmux, herdr,\n" +
			"or rex pane the session runs in instead (-n lines, default 40), which shows prompts and dialogs that\n" +
			"never reach the transcript. For an agent on another machine, name it by its whole ID and ask for at\n" +
			"most 200 lines; recognizable credentials are redacted.\n\n" +
			"--full prints each tool call with all of its input and output, and --follow goes on printing what the\n" +
			"agent says and does until you stop it (Ctrl-C); an agent should use `send --wait` instead. Both print\n" +
			"the last -n events across compactions, and --json prints them as events.\n\n" +
			"An org agent ID (<machine>/<session>) reads that agent wherever it runs. It shows the current context\n" +
			"run, from the last compaction on; --all shows every run, and --after shows only entries newer than the\n" +
			"cursor a previous `read --json` returned.\n\n" +
			"The name of a person prints your latest messages with them, which takes your own API key (see `cdrop inbox`).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, who, err := h.AgentCalled(cmd.Context(), args[0])
			switch {
			case err != nil:
				return err
			case who != nil && who.Kind == agentapi.KindPerson && (screen || full || follow || allRuns || after != ""):
				return fmt.Errorf("%s is a person: read shows your latest messages with them, and takes only -n and --json", args[0])
			case who != nil && who.Kind == agentapi.KindPerson:
				return h.YourMessagesWith(cmd, args[0], count, asJSON)
			case who != nil:
				return fmt.Errorf("%s is a group, which has nothing to read; read one of its members", args[0])
			}
			args[0] = id
			if full || follow {
				return h.Events(cmd, args[0], count, full, follow, asJSON)
			}
			m, machine, session, isOrg, err := h.OrgID(args[0])
			if err != nil {
				return err
			}
			switch {
			case isOrg && screen:
				if machine == m.Machine {
					args[0] = session
					break
				}
				if !cmd.Flags().Changed("messages") {
					count = 40
				}
				if count < 1 || count > agentapi.MaxPeekLines {
					return fmt.Errorf("--screen of an agent on another machine takes -n from 1 to %d", agentapi.MaxPeekLines)
				}
				client := agentapi.Client{Membership: m}
				res, err := client.Peek(cmd.Context(), agentapi.PeekRequest{ID: args[0], Lines: agentapi.PeekLines(count)})
				if err != nil {
					return err
				}
				h.Plain(&res.Screen)
				fmt.Fprintln(cmd.OutOrStdout(), res.Screen)
				return nil
			case isOrg:
				res, err := h.OrgRead(cmd.Context(), m, machine, session, agentapi.ReadOptions{Last: count, All: allRuns, After: after})
				if err != nil {
					return err
				}
				if asJSON {
					return h.WriteJSON(cmd.OutOrStdout(), res)
				}
				h.PrintReadHeader(cmd.OutOrStdout(), res.Agent.ID, res.Agent.Kind, res.Agent.Status, res.Agent.Cwd)
				h.PrintEntries(cmd.OutOrStdout(), res.Entries)
				return nil
			case allRuns || after != "":
				return fmt.Errorf("--all and --after work with org agent IDs (<machine>/<session>)")
			}
			env, providers, idx, err := h.Discover(cmd.Context())
			if err != nil {
				return err
			}
			s, err := idx.Resolve(args[0])
			if err != nil {
				return err
			}
			if screen {
				if !cmd.Flags().Changed("messages") {
					count = 40
				}
				text, err := agents.Capture(cmd.Context(), env, s, count)
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), text)
				return nil
			}
			p, err := agents.ProviderFor(providers, s.Agent)
			if err != nil {
				return err
			}
			msgs, err := p.Transcript(cmd.Context(), env, s)
			if err != nil {
				return err
			}
			msgs = agentapi.KeepLast(msgs, count, agents.IsMessage)
			if asJSON {
				return h.WriteMessages(cmd.OutOrStdout(), msgs)
			}
			h.PrintReadHeader(cmd.OutOrStdout(), s.ID, s.Agent, s.Status, s.Cwd)
			h.PrintEntries(cmd.OutOrStdout(), local.FromMessages(msgs))
			return nil
		},
	}
	cmd.Flags().IntVarP(&count, "messages", "n", 20, "number of recent messages to print (0 for all), or lines with --screen")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.Flags().BoolVar(&screen, "screen", false, "print the session's terminal pane instead of its transcript")
	cmd.Flags().BoolVar(&full, "full", false, "print each tool call with all of its input and output")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "go on printing what the agent says and does")
	cmd.Flags().BoolVar(&allRuns, "all", false, "with an org agent ID, every context run, not just the one since the last compaction")
	cmd.Flags().StringVar(&after, "after", "", "with an org agent ID, only entries newer than this cursor")
	cmd.MarkFlagsMutuallyExclusive("screen", "json")
	for _, name := range []string{"screen", "all", "after"} {
		cmd.MarkFlagsMutuallyExclusive("full", name)
		cmd.MarkFlagsMutuallyExclusive("follow", name)
	}
	return cmd
}
