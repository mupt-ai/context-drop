package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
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
	idx := agents.Discover(ctx, env, providers)
	idx.Sessions = visibleSessions(ctx, idx.Sessions)
	return env, providers, idx, idx.GroupError
}

func printWarnings(w io.Writer, idx agents.Index) {
	for _, warning := range idx.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warning)
	}
}

func newListCommand() *cobra.Command {
	var asJSON, topLevelOnly bool
	var startedBy, group string
	var filter sessionFilter
	var org orgFlags
	var all bool
	cmd := &cobra.Command{
		Use:     "list [SEARCH...]",
		Aliases: []string{"ls"},
		Short:   "List live agents and their subagents",
		Long: "List every live Claude Code, Codex, Pi, OpenCode, Muse Code, and Antigravity session on this machine, including subagents.\n" +
			"IDs are deterministic: the same session always gets the same ID.\n\n" +
			"Sessions are found from their processes, wherever they run. WHERE shows the tmux, herdr, or rex pane a\n" +
			"session runs in, or the app (claude desktop, codex desktop, conductor, t3 code) hosting it; --in,\n" +
			"--session, --window, and --pane keep only the sessions in that place.\n\n" +
			"Once this machine is in an org (`cdrop setup`), list shows every agent the org's machines share,\n" +
			"with IDs like <machine>/<session>, and every session on this machine, shared or not; --machine and --cwd\n" +
			"narrow it. A session here that the org cannot reach (the machine does not share it, or its daemon is not\n" +
			"connected) says `here only` under NETWORK: read, send, and ask reach it from this machine, and\n" +
			"`cdrop share` puts it on the network. --local shows only this machine's sessions, with their local\n" +
			"IDs and why each is on the network: `added` for the ones you put there with `cdrop share`, `folder`\n" +
			"or `all` where the machine shares them anyway, and `-` for the rest.\n\n" +
			"It lists the agents that are busy: blocked ones (waiting for an approval or an answer) first, then the\n" +
			"working, then the idle ones active in the last hour. --all lists the rest of the idle ones too, and in\n" +
			"an org the offline. SEARCH keeps the agents whose ID,\n" +
			"name, machine, directory, agent kind, or WHERE has every word in it, ignoring case. List prints at most\n" +
			"1000 agents: past that, search or filter for the ones you want.",
		Args:    cobra.ArbitraryArgs,
		PreRunE: taskCommand,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("group") && !agents.ValidGroup(group) {
				return fmt.Errorf("invalid task group")
			}
			if scope := pool.Task(cmd.Context()); scope != "" && !scope.Allows("") && !asJSON {
				fmt.Fprintf(cmd.OutOrStdout(), "Task group: %s\n", strings.TrimPrefix(string(scope), "agent:"))
			}
			if cmd.Flags().Changed("started-by") && (strings.TrimSpace(startedBy) == "" || startedBy == "me") {
				return fmt.Errorf("--started-by takes an explicit agent ID, hire name, or machine name")
			}
			view := pool.View{All: all, Search: searchWords(args), TopLevel: topLevelOnly}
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
					sel.Group = group
					return orgList(cmd, m, pool.ListQuery{Selector: sel, View: view, StartedBy: startedBy}, asJSON)
				}
			}
			if startedBy != "" {
				return fmt.Errorf("--started-by requires an org connection and cannot be used with --local")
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
			if group != "" {
				sessions = slices.DeleteFunc(sessions, func(s agents.Session) bool { return s.Group != group })
			}
			if org.cwd != "" {
				dir, err := filepath.Abs(org.cwd)
				if err != nil {
					return err
				}
				kept := sessions[:0]
				for _, s := range sessions {
					if (pool.Selector{Cwd: dir}).Matches(pool.Agent{Cwd: s.Cwd}) {
						kept = append(kept, s)
					}
				}
				sessions = kept
			}
			sessions, hidden := pool.Arrange(view, sessions, func(s agents.Session) pool.Row {
				r := pool.Row{ID: s.ID, Status: s.Status, Active: s.UpdatedAt, Text: []string{s.ID, s.Agent, s.Name, s.Title, s.Cwd, where(s)}}
				if s.Subagent {
					r.Root = s.ParentID
				}
				return r
			})
			if len(sessions) > pool.ListCap {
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
					if sessions == nil {
						sessions = []agents.Session{}
					}
					return writeJSON(cmd.OutOrStdout(), sessions)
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
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			header := "ID\tAGENT\tSTATUS\tACTIVE\tCWD\tNAME\tWHERE"
			hasGroup := slices.ContainsFunc(sessions, func(s agents.Session) bool { return s.Group != "" })
			if hasGroup {
				header += "\tGROUP"
			}
			if net != nil {
				header += "\tNETWORK"
			}
			fmt.Fprintln(w, header)
			for _, s := range sessions {
				id := s.ID
				if s.Subagent {
					id = "└ " + id
				}
				row := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s", id, s.Agent, s.Status, ago(s.UpdatedAt), shortPath(s.Cwd), label(s), where(s))
				if hasGroup {
					row += "\t" + firstNonEmptyString(s.Group, "-")
				}
				if net != nil {
					row += "\t" + firstNonEmptyString(net.by(s), "-")
				}
				fmt.Fprintln(w, row)
			}
			if err := w.Flush(); err != nil {
				return err
			}
			sayHidden(cmd.ErrOrStderr(), hidden, "idle")
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.Flags().StringVar(&group, "group", "", "only list this task group")
	cmd.Flags().StringVar(&startedBy, "started-by", "", "only list descendants of this agent ID, hire name, or machine in the org")
	cmd.Flags().BoolVar(&topLevelOnly, "top-level", false, "hide subagents")
	cmd.Flags().BoolVarP(&all, "all", "a", false, "also list idle agents, and offline ones in an org")
	filter.register(cmd, "only show")
	org.register(cmd, "only show")
	return cmd
}

func newReadCommand() *cobra.Command {
	var count int
	var asJSON, screen, allRuns bool
	var after string
	cmd := &cobra.Command{
		Use:   "read TARGET",
		Short: "Print an agent's recent transcript",
		Long: "Print the agent's status and the last messages of its transcript, with the tool calls between them one\n" +
			"line each and the calls it is making now. --screen prints the last lines of the tmux, herdr,\n" +
			"or rex pane the session runs in instead (-n lines, default 40), which shows prompts and dialogs that\n" +
			"never reach the transcript.\n\n" +
			"An org agent ID (<machine>/<session>) reads that agent wherever it runs. It shows the current context\n" +
			"run, from the last compaction on; --all shows every run, and --after shows only entries newer than the\n" +
			"cursor a previous `read --json` returned.",
		Args:    cobra.ExactArgs(1),
		PreRunE: taskCommand,
		RunE: func(cmd *cobra.Command, args []string) error {
			m, machine, session, isOrg, err := orgID(args[0])
			if err != nil {
				return err
			}
			switch {
			case isOrg && screen:
				if machine != m.Machine {
					return fmt.Errorf("--screen works only for agents on this machine")
				}
				args[0] = session
			case isOrg:
				res, err := orgRead(cmd.Context(), m, machine, session, pool.ReadOptions{Last: count, All: allRuns, After: after})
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
			msgs = agents.KeepLast(msgs, count, agents.IsMessage)
			if asJSON {
				if msgs == nil {
					msgs = []agents.Message{}
				}
				return writeJSON(cmd.OutOrStdout(), msgs)
			}
			printReadHeader(cmd.OutOrStdout(), s.ID, s.Agent, s.Status, s.Cwd)
			printEntries(cmd.OutOrStdout(), pool.FromMessages(msgs))
			return nil
		},
	}
	cmd.Flags().IntVarP(&count, "messages", "n", 20, "number of recent messages to print (0 for all), or lines with --screen")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.Flags().BoolVar(&screen, "screen", false, "print the session's terminal pane instead of its transcript")
	cmd.Flags().BoolVar(&allRuns, "all", false, "with an org agent ID, every context run, not just the one since the last compaction")
	cmd.Flags().StringVar(&after, "after", "", "with an org agent ID, only entries newer than this cursor")
	cmd.MarkFlagsMutuallyExclusive("screen", "json")
	return cmd
}

func newReplyCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reply TARGET MESSAGE...",
		Short: "Answer a person through an org extension",
		Long: "Post MESSAGE to a person, by their ID from `cdrop people` (like u_1a2b3c), or to people via an extension\n" +
			"target (such as #channel, @person, or scheme:target).\n" +
			"Use - as MESSAGE to read it from stdin. It is `send` for people only, never for agents, so a harness\n" +
			"can let agents run it without asking: `cdrop setup agents` allows it.",
		Args:    cobra.MinimumNArgs(2),
		PreRunE: taskCommand,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !pool.IsPeopleTarget(args[0]) && !pool.IsPersonID(args[0]) {
				if pool.MayBePerson(args[0]) {
					return fmt.Errorf("reply reaches a person by their ID, like u_1a2b3c, never by their name: `cdrop people` lists them")
				}
				return fmt.Errorf("reply is for people (a person's ID, #channel, @person, or scheme:target); use `cdrop send` for %s", args[0])
			}
			text := strings.Join(args[1:], " ")
			if text == "-" {
				data, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return err
				}
				text = string(data)
			}
			return sendToPeople(cmd, args[0], strings.TrimSpace(text), "")
		},
	}
	return cmd
}

func newSendCommand() *cobra.Command {
	var from string
	var files []string
	var wait, all, ask bool
	var timeout time.Duration
	var filter sessionFilter
	var org orgFlags
	cmd := &cobra.Command{
		Use:   "send TARGET MESSAGE... | send --all [filters] MESSAGE...",
		Short: "Send a message to an agent, a group of agents, or a person",
		Long: "Deliver MESSAGE into a live session as if it were the next prompt. Use - as MESSAGE to read it from stdin.\n\n" +
			"--all sends it to every live top-level session that matches --agent, --in, --session, --window, and --pane,\n" +
			"except the session running this command. With --wait, it waits for every reply and prints them in turn.\n\n" +
			"Delivery uses each agent's own channel: Claude Code's peer socket, Codex's turn/steer or `codex queue`, the OpenCode service API, a Muse Code or Antigravity terminal pane,\n" +
			"the Context Drop Pi extension (see `cdrop setup pi`), or for Pi sessions without it, the tmux, herdr,\n" +
			"or rex pane they run in. Claude Code subagents receive messages through their parent session.\n\n" +
			"--file hands the recipient a file on this machine: its absolute path is listed under the message, so the\n" +
			"agent reads it in place and nothing is uploaded. Use `cdrop upload` for a link to share elsewhere.\n\n" +
			"TARGET can also be a person: their ID from `cdrop people` (like u_1a2b3c, never their name) reaches them\n" +
			"over the first way the org's extensions reach them, when no agent here has that ID; an extension's own\n" +
			"target (#channel, @person, scheme:target) reaches a place there.\n\n" +
			"For what the agent knows or has done, `cdrop ask` gets the answer from a copy of it, without interrupting it.",
		Args:    cobra.MinimumNArgs(1),
		PreRunE: taskCommand,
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
			text := strings.Join(words, " ")
			if text == "-" {
				data, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return err
				}
				text = string(data)
			}
			text = strings.TrimSpace(text)
			if !all && pool.IsPeopleTarget(args[0]) {
				if wait || ask || len(files) > 0 || filter.set() || org.set() {
					return fmt.Errorf("a person's target takes a message only, not --wait, --ask, --file, or filters (replies come back to the sending agent; use `cdrop upload` for a link)")
				}
				return sendToPeople(cmd, args[0], text, from)
			}
			if ask {
				if all || wait || len(files) > 0 || filter.set() || org.set() {
					return fmt.Errorf("--ask takes one TARGET and a question, without --all, --wait, --file, or filters")
				}
				return runAsk(cmd, args[0], text, from, false)
			}
			if !all || !org.local {
				// An org target, or --all across a joined org, goes through the server.
				var target pool.Selector
				var m pool.Membership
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
						m, target = mm, pool.Selector{ID: args[0]}
					}
				}
				if !target.IsZero() {
					if len(files) > 0 {
						return fmt.Errorf("--file works only for agents on this machine; use `cdrop upload` for a link")
					}
					if wait && target.ID == "" {
						return fmt.Errorf("--wait across an org works for one agent at a time")
					}
					agent := callerAgent(cmd.Context())
					if wait {
						return orgSendWait(cmd, m, target.ID, text, from, agent, timeout)
					}
					return orgSend(cmd, m, target, text, from, agent)
				}
			}
			if org.set() {
				return fmt.Errorf("--machine and --cwd work with --all across an org")
			}
			text, err := withFiles(text, files)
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
				if errors.Is(err, agents.ErrNotFound) && pool.MayBePerson(args[0]) {
					// A person's ID no agent here has is a person's, in an org; a name is never taken for one.
					if _, isJoined, _ := joined(); isJoined {
						if !pool.IsPersonID(args[0]) {
							return notAPersonID(args[0], err)
						}
						if wait || len(files) > 0 {
							return fmt.Errorf("no agent here is called %q, and a person takes a message only, not --wait or --file (their answer comes back to the sending agent; use `cdrop upload` for a link)", args[0])
						}
						return sendToPeople(cmd, args[0], text, from)
					}
				}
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
				got, err := agents.Send(cmd.Context(), env, providers, idx, target, text, opts)
				outcomes = append(outcomes, sentTo{session: target, via: got.Delivery, at: at, err: err})
				if err != nil {
					if !all {
						report(outcomes)
						return err
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "failed to send to %s: %v\n", target.ID, err)
					failed++
					continue
				}
				if got.ID != target.ID {
					fmt.Fprintf(cmd.ErrOrStderr(), "relayed to %s through parent %s via %s\n", target.ID, got.ID, got.Delivery)
				} else {
					fmt.Fprintf(cmd.ErrOrStderr(), "sent to %s via %s\n", got.ID, got.Delivery)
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
						fmt.Fprintf(cmd.ErrOrStderr(), "no reply from %s: %v\n", delivered[i].got.ID, r.err)
						failed++
						continue
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "%s is %s\n", r.final.ID, r.final.Status)
					if all {
						fmt.Fprintf(cmd.OutOrStdout(), "== %s\n", r.final.ID)
					}
					printEntries(cmd.OutOrStdout(), pool.FromMessages(r.msgs))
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
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "how long --wait waits")
	cmd.Flags().BoolVar(&all, "all", false, "send to every live top-level session that matches the filters, except your own")
	// `cdrop ask` is the name for this. The flag stays, out of the help, for the scripts that use it.
	cmd.Flags().BoolVar(&ask, "ask", false, "have a copy of the agent answer the question, without interrupting it")
	_ = cmd.Flags().MarkHidden("ask")
	filter.register(cmd, "with --all, only send to")
	org.register(cmd, "with --all, only send to")
	return cmd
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
		Args:    cobra.MinimumNArgs(2),
		PreRunE: taskCommand,
		RunE: func(cmd *cobra.Command, args []string) error {
			if pool.IsPeopleTarget(args[0]) {
				return fmt.Errorf("ask is for agents; `cdrop send PERSON-ID QUESTION` asks a person, and their answer comes back to the agent that sent it")
			}
			text := strings.Join(args[1:], " ")
			if text == "-" {
				data, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return err
				}
				text = string(data)
			}
			return runAsk(cmd, args[0], strings.TrimSpace(text), from, asJSON)
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "name the asker when it is not an agent (an agent asking is named by its ID)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// runAsk prints the answer to a question about the target session, from a copy of it. An agent on
// another machine in the org is asked about on that machine.
func runAsk(cmd *cobra.Command, target, question, from string, asJSON bool) error {
	m, machine, session, isOrg, err := orgID(target)
	if err != nil {
		return err
	}
	res := pool.AskResult{ID: target}
	if isOrg && machine != m.Machine {
		res, err = (pool.Client{Membership: m}).Ask(cmd.Context(), pool.AskRequest{ID: target, Question: question, From: from, Agent: callerAgent(cmd.Context())})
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
