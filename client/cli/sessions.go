package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/client/agents"
	"contextdrop.dev/context-drop/client/local"
	"contextdrop.dev/context-drop/core/agentapi"
	"github.com/spf13/cobra"
)

// Seams for tests.
var (
	newEnv       = agents.NewEnv
	allProviders = agents.Providers
)

func discover(ctx context.Context) (*agents.Env, []agents.Provider, agents.Index, error) {
	env, err := newEnv()
	if err != nil {
		return nil, nil, agents.Index{}, err
	}
	providers := allProviders()
	return env, providers, agents.Discover(ctx, env, providers), nil
}

func printWarnings(w io.Writer, idx agents.Index) {
	for _, warning := range idx.Warnings {
		sayWarning(w, "%s", warning)
	}
}

func newListCommand() *cobra.Command {
	var asJSON, topLevelOnly bool
	var startedBy string
	var filter sessionFilter
	var org orgFlags
	var all, conversations bool
	var statuses []string
	var owner string
	var since time.Duration
	cmd := &cobra.Command{
		Use:     "list [SEARCH...]",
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
				return listConversations(cmd, searchWords(args), since, asJSON)
			}
			if since != 0 {
				return fmt.Errorf("--since goes with --conversations")
			}
			if err := checkStatuses(statuses); err != nil {
				return err
			}
			// Asking for a status or a person's agents asks for all of them, however long idle.
			view := agentapi.View{All: all || len(statuses) > 0 || owner != "", Search: searchWords(args), TopLevel: topLevelOnly}
			if !org.local {
				m, isJoined, err := joined()
				if err != nil {
					return err
				}
				if isJoined {
					sel, err := org.selector(filter)
					if err != nil {
						return err
					}
					return orgList(cmd, m, agentapi.ListQuery{Selector: sel, View: view, StartedBy: startedBy, Statuses: statuses, Owner: owner}, asJSON)
				}
			}
			if startedBy != "" {
				return fmt.Errorf("--started-by requires an org connection and cannot be used with --local")
			}
			if owner != "" {
				return fmt.Errorf("--owner requires an org connection and cannot be used with --local")
			}
			if org.machine != "" {
				return fmt.Errorf("--machine works across an org; this machine has not joined one, or --local was given")
			}
			env, _, idx, err := discover(cmd.Context())
			if err != nil {
				return err
			}
			printWarnings(cmd.ErrOrStderr(), idx)
			agents.Locate(cmd.Context(), env, idx.Sessions)
			sessions := filter.apply(cmd.Context(), env, idx.Sessions)
			if len(statuses) > 0 {
				sessions = slices.DeleteFunc(slices.Clone(sessions), func(s agents.Session) bool { return !slices.Contains(statuses, s.Status) })
			}
			if org.cwd != "" {
				dir, err := filepath.Abs(org.cwd)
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
				r := agentapi.Row{ID: s.ID, Status: s.Status, Active: s.UpdatedAt, Text: []string{s.ID, s.Agent, s.Name, s.Title, s.Cwd, where(s)}}
				if s.Subagent {
					r.Root = s.ParentID
				}
				return r
			})
			if len(sessions) > agentapi.ListCap {
				return errListTooLong(len(sessions))
			}
			// On a machine in an org, NETWORK says which of its agents the org can reach, and why.
			var net *network
			if _, isJoined, _ := joined(); isJoined {
				net, _ = readNetwork()
			}
			if asJSON {
				sayHidden(cmd.ErrOrStderr(), hidden, "idle")
				if net == nil {
					return writeJSONList(cmd.OutOrStdout(), sessions)
				}
				// Network is why the org can reach the session: "added", "folder", or "all"; "" when it cannot.
				type listed struct {
					agents.Session
					Network string `json:"network"`
				}
				out := []listed{}
				for _, s := range sessions {
					out = append(out, listed{s, net.by(s)})
				}
				return writeJSON(cmd.OutOrStdout(), out)
			}
			if len(sessions) == 0 {
				if hidden > 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "No agent sessions are working or blocked.")
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), "No live agent sessions.")
				}
				sayHidden(cmd.ErrOrStderr(), hidden, "idle")
				return nil
			}
			columns := []string{"ID", "KIND", "STATUS", "ACTIVE", "CWD", "NAME", "WHERE"}
			if net != nil {
				columns = append(columns, "NETWORK")
			}
			t := newTable(cmd.OutOrStdout(), columns...)
			for _, s := range sessions {
				id := s.ID
				if s.Subagent {
					id = "└ " + id
				}
				row := []string{id, s.Agent, s.Status, ago(s.UpdatedAt), shortPath(s.Cwd), label(s), where(s)}
				if net != nil {
					row = append(row, cmp.Or(net.by(s), "-"))
				}
				t.row(row...)
			}
			if err := t.flush(); err != nil {
				return err
			}
			sayHidden(cmd.ErrOrStderr(), hidden, "idle")
			return nil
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
	filter.register(cmd, "only show")
	org.register(cmd, "only show")
	// --conversations is its own listing, of pairs: what picks among agents does not apply to it.
	for _, name := range []string{"all", "status", "owner", "started-by", "top-level", "agent", "in", "session", "window", "pane", "machine", "cwd", "local"} {
		cmd.MarkFlagsMutuallyExclusive("conversations", name)
	}
	return cmd
}

func newReadCommand() *cobra.Command {
	var count int
	var asJSON, screen, allRuns bool
	var after string
	var full, follow bool
	cmd := &cobra.Command{
		Use:   "read TARGET",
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
			id, who, err := agentCalled(cmd.Context(), args[0])
			switch {
			case err != nil:
				return err
			case who != nil && who.Kind == agentapi.KindPerson && (screen || full || follow || allRuns || after != ""):
				return fmt.Errorf("%s is a person: read shows your latest messages with them, and takes only -n and --json", args[0])
			case who != nil && who.Kind == agentapi.KindPerson:
				return yourMessagesWith(cmd, args[0], count, asJSON)
			case who != nil:
				return fmt.Errorf("%s is a group, which has nothing to read; read one of its members", args[0])
			}
			args[0] = id
			if full || follow {
				id, read, err := agentEvents(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				return printEvents(cmd.Context(), cmd.OutOrStdout(), id, read, count, full, follow, asJSON)
			}
			m, machine, session, isOrg, err := orgID(args[0])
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
				plain(&res.Screen)
				fmt.Fprintln(cmd.OutOrStdout(), res.Screen)
				return nil
			case isOrg:
				res, err := orgRead(cmd.Context(), m, machine, session, agentapi.ReadOptions{Last: count, All: allRuns, After: after})
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				printReadHeader(cmd.OutOrStdout(), res.Agent.ID, res.Agent.Kind, res.Agent.Status, res.Agent.Cwd)
				printEntries(cmd.OutOrStdout(), res.Entries)
				return nil
			case allRuns || after != "":
				return fmt.Errorf("--all and --after work with org agent IDs (<machine>/<session>)")
			}
			env, providers, idx, err := discover(cmd.Context())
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
				return writeJSONList(cmd.OutOrStdout(), msgs)
			}
			printReadHeader(cmd.OutOrStdout(), s.ID, s.Agent, s.Status, s.Cwd)
			printEntries(cmd.OutOrStdout(), local.FromMessages(msgs))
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

func newSendCommand() *cobra.Command {
	var from string
	var files []string
	var wait, all bool
	var timeout time.Duration
	var key string
	var filter sessionFilter
	var org orgFlags
	cmd := &cobra.Command{
		Use:   "send TARGET MESSAGE... | send --all [filters] MESSAGE...",
		Short: "Send a message to an agent, a group of agents, or a person",
		Long: "Deliver MESSAGE into a live session as if it were the next prompt. Use - as MESSAGE to read it from stdin.\n\n" +
			"--all sends it to every live top-level session that matches --agent, --in, --session, --window, and --pane,\n" +
			"except the session running this command. With --wait, it waits for every reply and prints them in turn.\n\n" +
			"Delivery uses each agent's own channel: Claude Code's peer socket, Codex's turn/steer or `codex queue`, the OpenCode service API, an Antigravity terminal pane,\n" +
			"the Context Drop Pi extension (see `cdrop setup pi`), or for Pi sessions without it, the tmux, herdr,\n" +
			"or rex pane they run in. Claude Code subagents receive messages through their parent session.\n\n" +
			"--file hands the recipient a file on this machine: its absolute path is listed under the message, so the\n" +
			"agent reads it in place and nothing is uploaded. Use `cdrop upload` for a link to share elsewhere.\n\n" +
			"TARGET can also be a person, a group or a hire in the org, by the name `cdrop list` shows, which wins over a\n" +
			"session of that name here, or a destination shown by `cdrop extension list`.\n\n" +
			"For what the agent knows or has done, `cdrop ask` gets the answer from a copy of it, without interrupting it.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if filter.set() && !all {
				return fmt.Errorf("--agent, --in, --session, --window, and --pane need --all")
			}
			if !all && len(args) < 2 {
				return fmt.Errorf("give a TARGET and a MESSAGE, or --all and a MESSAGE")
			}
			words := args
			if !all {
				words = args[1:]
			}
			text, err := messageText(cmd, words)
			if err != nil {
				return err
			}
			if !all && !org.local {
				id, who, err := agentCalled(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				_, _, _, isOrg, err := orgID(id)
				if err != nil {
					return err
				}
				args[0] = id
				notAgent := who != nil || agentapi.IsPeopleTarget(id) || agentapi.IsPersonID(id)
				switch {
				case notAgent && (wait || len(files) > 0):
					return fmt.Errorf("a person, a group or a place takes a message only, not --wait or --file (answers come back to the sending agent; use `cdrop upload` for a link)")
				case key != "" && (wait || len(files) > 0 || !notAgent && !isOrg):
					return fmt.Errorf("--idempotency-key takes one member of the org, by name or org ID, and a message, without --wait or --file: the org's server is what remembers it")
				case notAgent || key != "":
					m, err := orgMembership()
					if err != nil {
						return err
					}
					return orgSend(cmd, m, agentapi.SendRequest{To: id, Text: text, From: from, IdempotencyKey: key})
				}
			} else if key != "" {
				return fmt.Errorf("--idempotency-key takes one member of the org, not --all or --local")
			}
			if !all || !org.local {
				// An org target, or --all across a joined org, goes through the server.
				var target agentapi.Selector
				var m agentapi.Membership
				if all {
					var isJoined bool
					var err error
					if m, isJoined, err = joined(); err != nil {
						return err
					}
					if isJoined {
						if target, err = org.selector(filter); err != nil {
							return err
						}
						target.All = true
					}
				} else {
					mm, machine, session, isOrg, err := orgID(args[0])
					if err != nil {
						return err
					}
					if isOrg && machine == mm.Machine {
						args[0] = session // this machine's own agent: deliver locally
					} else if isOrg {
						m, target = mm, agentapi.Selector{ID: args[0]}
					}
				}
				if !target.IsZero() {
					if len(files) > 0 {
						return fmt.Errorf("--file works only for agents on this machine; use `cdrop upload` for a link")
					}
					if wait && target.ID == "" {
						return fmt.Errorf("--wait across an org works for one agent at a time")
					}
					if wait {
						return orgSendWait(cmd, m, target.ID, text, from, timeout)
					}
					return orgSend(cmd, m, agentapi.SendRequest{Target: target, Text: text, From: from})
				}
			}
			if org.set() {
				return fmt.Errorf("--machine and --cwd work with --all across an org")
			}
			text, err = withFiles(text, files)
			if err != nil {
				return err
			}
			env, providers, idx, err := discover(cmd.Context())
			if err != nil {
				return err
			}
			opts := agents.SendOptions{From: from}
			// report tells the org's console what an agent here said to other agents here.
			report := func([]sentTo) {}
			if me, err := agents.Self(cmd.Context(), env, idx, selfPID()); err == nil {
				opts.ReplyTo = me.ID
				report = func(to []sentTo) { reportSent(cmd.Context(), me, "send", text, "", to) }
			}
			var targets []agents.Session
			if all {
				targets = withoutSelf(cmd.Context(), env, idx, topLevel(filter.apply(cmd.Context(), env, idx.Sessions)))
				if len(targets) == 0 {
					return errNoGroup
				}
			} else {
				target, err := idx.Resolve(args[0])
				if err != nil {
					return err
				}
				targets = []agents.Session{target}
			}
			type sent struct {
				got   agents.Session
				since time.Time
				prior int
			}
			var delivered []sent
			var outcomes []sentTo
			var failed int
			for _, target := range targets {
				since := time.Now().Add(-5 * time.Second)
				prior := 0
				if wait {
					prior = priorMatches(cmd.Context(), env, providers, idx, target, text, since)
				}
				at := time.Now()
				got, _, err := agents.Send(cmd.Context(), env, providers, idx, target, text, opts)
				outcomes = append(outcomes, sentTo{session: target, via: got.Delivery, at: at, err: err})
				if err != nil {
					if !all {
						report(outcomes)
						return err
					}
					sayFailed(cmd.ErrOrStderr(), "failed to send to %s: %v", target.ID, err)
					failed++
					continue
				}
				if got.ID != target.ID {
					fmt.Fprintf(cmd.ErrOrStderr(), "relayed to %s through parent %s via %s\n", target.ID, got.ID, got.Delivery)
				} else {
					sayDone(cmd.ErrOrStderr(), "sent to %s via %s", got.ID, got.Delivery)
				}
				delivered = append(delivered, sent{got, since, prior})
			}
			report(outcomes)
			if wait {
				type reply struct {
					msgs  []agents.Message
					final agents.Session
					err   error
				}
				replies := make([]reply, len(delivered))
				ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
				defer cancel()
				var wg sync.WaitGroup
				for i, d := range delivered {
					wg.Add(1)
					go func(i int, d sent) {
						defer wg.Done()
						msgs, final, err := agents.WaitForReply(ctx, newEnv, providers, d.got, agents.WaitOptions{
							Timeout: timeout, Sent: text, Since: d.since, PriorMatches: d.prior,
						})
						replies[i] = reply{msgs, final, err}
					}(i, d)
				}
				wg.Wait()
				for i, r := range replies {
					if r.err != nil {
						if !all {
							return r.err
						}
						sayFailed(cmd.ErrOrStderr(), "no reply from %s: %v", delivered[i].got.ID, r.err)
						failed++
						continue
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "%s is %s\n", r.final.ID, r.final.Status)
					if all {
						fmt.Fprintf(cmd.OutOrStdout(), "== %s\n", r.final.ID)
					}
					printEntries(cmd.OutOrStdout(), local.FromMessages(r.msgs))
				}
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d sessions did not get the message or reply", failed, len(targets))
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&files, "file", nil, "attach a local file by its absolute path (repeatable)")
	cmd.Flags().StringVar(&from, "from", "", "name the sender when it is not an agent (an agent sending is named by its ID)")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for the reply and print it")
	cmd.Flags().StringVar(&key, "idempotency-key", "", "to one member of the org: send once however often you retry with this value, within a day")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "how long --wait waits")
	cmd.Flags().BoolVar(&all, "all", false, "send to every live top-level session that matches the filters, except your own")
	filter.register(cmd, "with --all, only send to")
	org.register(cmd, "with --all, only send to")
	return cmd
}

// messageText is the words of a message as they were typed, or, for a "-" alone, what is on standard input.
func messageText(cmd *cobra.Command, words []string) (string, error) {
	text := strings.Join(words, " ")
	if text == "-" {
		data, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return "", err
		}
		text = string(data)
	}
	return strings.TrimSpace(text), nil
}

// priorMatches counts messages in the receiving transcript that already look
// like text, so --wait does not mistake an earlier identical prompt for this one.
func priorMatches(ctx context.Context, env *agents.Env, providers []agents.Provider, idx agents.Index, target agents.Session, text string, since time.Time) int {
	recipient := agents.Receiver(idx, target)
	p, err := agents.ProviderFor(providers, recipient.Agent)
	if err != nil {
		return 0
	}
	msgs, err := p.Transcript(ctx, env, recipient)
	if err != nil {
		return 0
	}
	return agents.SentMatches(msgs, text, since)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// writeJSONList is writeJSON for a list, which is [] and not null when it holds nothing.
func writeJSONList[T any](w io.Writer, list []T) error {
	if list == nil {
		list = []T{}
	}
	return writeJSON(w, list)
}

// where is the WHERE column: the pane a session runs in, or the app hosting it.
func where(s agents.Session) string {
	if s.Location != nil {
		return s.Location.String()
	}
	if s.App != "" {
		return agents.AppLabel(s.App)
	}
	return "-"
}

func label(s agents.Session) string {
	parts := []string{}
	if s.Name != "" {
		parts = append(parts, s.Name)
	}
	if s.Title != "" && s.Title != s.Name {
		parts = append(parts, s.Title)
	}
	return truncateRunes(strings.Join(strings.Fields(strings.Join(parts, " — ")), " "), 70)
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

func shortPath(p string) string {
	if home, err := userHome(); err == nil && home != "" && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// withFiles lists local files under a message so the recipient can read them
// in place. Every file must exist; paths are made absolute.
func withFiles(text string, files []string) (string, error) {
	if len(files) == 0 {
		return text, nil
	}
	var b strings.Builder
	b.WriteString(text)
	b.WriteString("\n\nFiles (on this machine; read them in place):")
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return "", fmt.Errorf("--file %s: %w", f, err)
		}
		if info.IsDir() {
			fmt.Fprintf(&b, "\n- %s/ (directory)", abs)
		} else {
			fmt.Fprintf(&b, "\n- %s (%d bytes)", abs, info.Size())
		}
	}
	return b.String(), nil
}

func newAskCommand() *cobra.Command {
	var from string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ask TARGET QUESTION...",
		Short: "Ask an agent a question without interrupting it",
		Long: "Answer QUESTION for the agent: a copy of its session answers, made by the agent's own program (or, for a\n" +
			"session that cannot be copied, its transcript is read). The copy may read files in the agent's directory,\n" +
			"never change them, and the agent never sees the question and keeps working. Use - as QUESTION to read it\n" +
			"from stdin.\n\n" +
			"Use it for what the agent knows or has done; anything it must agree to or act on is a message (`cdrop send`).\n" +
			"An agent on another machine in the org is answered for on that machine.",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			text, err := messageText(cmd, args[1:])
			if err != nil {
				return err
			}
			return runAsk(cmd, args[0], text, from, asJSON)
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "name the asker when it is not an agent (an agent asking is named by its ID)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// runAsk prints the answer to a question about the target session, from a copy of it. An agent on
// another machine in the org is asked about on that machine.
func runAsk(cmd *cobra.Command, target, question, from string, asJSON bool) error {
	target, who, err := agentCalled(cmd.Context(), target)
	if err != nil {
		return err
	}
	if who != nil || agentapi.IsPeopleTarget(target) {
		return errNotAsked(target)
	}
	m, machine, session, isOrg, err := orgID(target)
	if err != nil {
		return err
	}
	res := agentapi.AskResult{ID: target}
	if isOrg && machine != m.Machine {
		res, err = (agentapi.Client{Membership: m}).Ask(cmd.Context(), agentapi.AskRequest{ID: target, Question: question, From: from, Agent: callerAgent(cmd.Context())})
	} else {
		if !isOrg {
			session = target // an org ID for this machine's own agent is asked here too
		}
		res.Answer, err = localAsk(cmd.Context(), session, question, from)
	}
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSON(cmd.OutOrStdout(), res)
	}
	plain(&res.Answer)
	fmt.Fprintln(cmd.OutOrStdout(), res.Answer)
	return nil
}

// searchWords is `list`'s search: one word per argument word, with a leading ~ standing for the home
// directory as CWD prints it.
func searchWords(args []string) []string {
	words := strings.Fields(strings.Join(args, " "))
	home, _ := userHome()
	for i, w := range words {
		if home != "" && (w == "~" || strings.HasPrefix(w, "~/")) {
			words[i] = home + w[1:]
		}
	}
	return words
}
