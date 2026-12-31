package bundled

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
	"contextdrop.dev/context-drop/legacy/client/local"
	"contextdrop.dev/context-drop/legacy/mods"
	"github.com/spf13/cobra"
)

func (h Host) newSendCommand() *cobra.Command {
	var from string
	var files []string
	var wait, all bool
	var timeout time.Duration
	var key string
	var filters Filters
	cmd := &cobra.Command{
		GroupID: "agents", Use: "send TARGET MESSAGE... | send --all [filters] MESSAGE...",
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
			if filters.Set() && !all {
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
			req := agentapi.SendRequest{From: from, Text: text, IdempotencyKey: key}
			if all {
				req.Target.All = true
			} else {
				req.To = args[0]
			}
			base := mods.Base{Deliver: func(ctx context.Context, d mods.Delivery) (agentapi.SendResponse, error) {
				return agentapi.SendResponse{}, h.deliver(cmd, d, files, filters, wait, timeout)
			}}
			_, err = invoke(cmd.Context(), base, "send", req)
			return err
		},
	}
	cmd.Flags().StringArrayVar(&files, "file", nil, "attach a local file by its absolute path (repeatable)")
	cmd.Flags().StringVar(&from, "from", "", "name the sender when it is not an agent (an agent sending is named by its ID)")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for the reply and print it")
	cmd.Flags().StringVar(&key, "idempotency-key", "", "to one member of the org: send once however often you retry with this value, within a day")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "how long --wait waits")
	cmd.Flags().BoolVar(&all, "all", false, "send to every live top-level session that matches the filters, except your own")
	filters = h.Filters(cmd, "with --all, only send to")
	return cmd
}

func invoke(ctx context.Context, base mods.Base, name string, input any) (any, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	return base.Call(ctx, mods.BasePrefix+name, raw, 0)
}

// deliver handles the terminal's local attachments, session selection, and
// waiting for replies. Wire addresses stay opaque when forwarded to an org.
func (h Host) deliver(cmd *cobra.Command, d mods.Delivery, files []string, filters Filters, wait bool, timeout time.Duration) error {
	targetID, text, from, key, all := d.Address(), d.Text, d.From, d.IdempotencyKey, d.Target.All
	var err error
	if !all && !filters.Local() {
		id, who, err := h.AgentCalled(cmd.Context(), targetID)
		if err != nil {
			return err
		}
		_, _, _, isOrg, err := h.OrgID(id)
		if err != nil {
			return err
		}
		targetID = id
		notAgent := who != nil || agentapi.IsPeopleTarget(id) || agentapi.IsPersonID(id)
		switch {
		case notAgent && (wait || len(files) > 0):
			return fmt.Errorf("a person, a group or a place takes a message only, not --wait or --file (answers come back to the sending agent; use `cdrop upload` for a link)")
		case key != "" && (wait || len(files) > 0 || !notAgent && !isOrg):
			return fmt.Errorf("--idempotency-key takes one member of the org, by name or org ID, and a message, without --wait or --file: the org's server is what remembers it")
		case notAgent || key != "":
			m, err := h.OrgMembership()
			if err != nil {
				return err
			}
			return h.orgSend(cmd, m, agentapi.SendRequest{To: id, Text: text, From: from, IdempotencyKey: key})
		}
	} else if key != "" {
		return fmt.Errorf("--idempotency-key takes one member of the org, not --all or --local")
	}
	if !all || !filters.Local() {
		// An org target, or --all across a joined org, goes through the server.
		var target agentapi.Selector
		var m agentapi.Membership
		if all {
			var isJoined bool
			var err error
			if m, isJoined, err = h.Joined(); err != nil {
				return err
			}
			if isJoined {
				if target, err = filters.Selector(); err != nil {
					return err
				}
				target.All = true
			}
		} else {
			mm, machine, session, isOrg, err := h.OrgID(targetID)
			if err != nil {
				return err
			}
			if isOrg && machine == mm.Machine {
				targetID = session // this machine's own agent: deliver locally
			} else if isOrg {
				m, target = mm, agentapi.Selector{ID: targetID}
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
				return h.orgSendWait(cmd, m, target.ID, text, from, timeout)
			}
			return h.orgSend(cmd, m, agentapi.SendRequest{Target: target, Text: text, From: from})
		}
	}
	if filters.OrgSet() {
		return fmt.Errorf("--machine and --cwd work with --all across an org")
	}
	text, err = h.WithFiles(text, files)
	if err != nil {
		return err
	}
	env, providers, idx, err := h.Discover(cmd.Context())
	if err != nil {
		return err
	}
	opts := agents.SendOptions{From: from}
	// report tells the org's console what an agent here said to other agents here.
	report := func([]Outcome) {}
	if me, err := agents.Self(cmd.Context(), env, idx, h.SelfPID()); err == nil {
		opts.ReplyTo = me.ID
		report = func(to []Outcome) { h.ReportSent(cmd.Context(), me, "send", text, "", to) }
	}
	var targets []agents.Session
	if all {
		targets = filters.Targets(cmd.Context(), env, idx)
		if len(targets) == 0 {
			return h.ErrNoGroup
		}
	} else {
		target, err := idx.Resolve(targetID)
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
	var outcomes []Outcome
	var failed int
	for _, target := range targets {
		since := time.Now().Add(-5 * time.Second)
		prior := 0
		if wait {
			prior = h.PriorMatches(cmd.Context(), env, providers, idx, target, text, since)
		}
		at := time.Now()
		got, _, err := agents.Send(cmd.Context(), env, providers, idx, target, text, opts)
		outcomes = append(outcomes, Outcome{target, got.Delivery, at, err})
		if err != nil {
			if !all {
				report(outcomes)
				return err
			}
			h.SayFailed(cmd.ErrOrStderr(), "failed to send to %s: %v", target.ID, err)
			failed++
			continue
		}
		if got.ID != target.ID {
			fmt.Fprintf(cmd.ErrOrStderr(), "relayed to %s through parent %s via %s\n", target.ID, got.ID, got.Delivery)
		} else {
			h.SayDone(cmd.ErrOrStderr(), "sent to %s via %s", got.ID, got.Delivery)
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
				msgs, final, err := agents.WaitForReply(ctx, h.NewEnv, providers, d.got, agents.WaitOptions{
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
				h.SayFailed(cmd.ErrOrStderr(), "no reply from %s: %v", delivered[i].got.ID, r.err)
				failed++
				continue
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "%s is %s\n", r.final.ID, r.final.Status)
			if all {
				fmt.Fprintf(cmd.OutOrStdout(), "== %s\n", r.final.ID)
			}
			h.PrintEntries(cmd.OutOrStdout(), local.FromMessages(r.msgs))
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d sessions did not get the message or reply", failed, len(targets))
	}
	return nil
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

func (h Host) newAskCommand() *cobra.Command {
	var from string
	var asJSON bool
	cmd := &cobra.Command{
		GroupID: "agents", Use: "ask TARGET QUESTION...",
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
			return h.runAsk(cmd, args[0], text, from, asJSON)
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "name the asker when it is not an agent (an agent asking is named by its ID)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// runAsk prints the answer to a question about the target session, from a copy of it. An agent on
// another machine in the org is asked about on that machine.
func (h Host) runAsk(cmd *cobra.Command, target, question, from string, asJSON bool) error {
	out, err := invoke(cmd.Context(), mods.Base{Ask: h.ask}, "ask", agentapi.AskRequest{ID: target, Question: question, From: from})
	if err != nil {
		return err
	}
	res := out.(agentapi.AskResult)
	if asJSON {
		return h.WriteJSON(cmd.OutOrStdout(), res)
	}
	h.Plain(&res.Answer)
	fmt.Fprintln(cmd.OutOrStdout(), res.Answer)
	return nil
}

func (h Host) ask(ctx context.Context, in agentapi.AskRequest) (agentapi.AskResult, error) {
	target, question, from := in.ID, in.Question, in.From
	target, who, err := h.AgentCalled(ctx, target)
	if err != nil {
		return agentapi.AskResult{}, err
	}
	if who != nil || agentapi.IsPeopleTarget(target) {
		return agentapi.AskResult{}, errNotAsked(target)
	}
	m, machine, session, isOrg, err := h.OrgID(target)
	if err != nil {
		return agentapi.AskResult{}, err
	}
	res := agentapi.AskResult{ID: target}
	if isOrg && machine != m.Machine {
		res, err = (agentapi.Client{Membership: m}).Ask(ctx, agentapi.AskRequest{ID: target, Question: question, From: from, Agent: h.CallerAgent(ctx)})
	} else {
		if !isOrg {
			session = target // an org ID for this machine's own agent is asked here too
		}
		res.Answer, err = h.LocalAsk(ctx, session, question, from)
	}
	if err != nil {
		return agentapi.AskResult{}, err
	}
	return res, nil
}

func (h Host) newReplyCommand() *cobra.Command {
	return &cobra.Command{
		GroupID: "people", Use: "reply MESSAGE_ID TEXT...",
		Long: "Answer a message in your inbox, by the ID `cdrop inbox` prints: whoever sent it gets your words. Use - as TEXT to\n" +
			"read it from stdin. It takes your own API key, one that can Message: set " + h.KeyEnv + ", or type it when asked.",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			text, err := messageText(cmd, args[1:])
			if err != nil {
				return err
			}
			base := mods.Base{Deliver: func(ctx context.Context, d mods.Delivery) (agentapi.SendResponse, error) {
				var sent agentapi.SendResponse
				call, err := h.AsPerson(cmd, "Message")
				if err != nil {
					return sent, err
				}
				err = call("POST", "/v1/messages/"+url.PathEscape(d.ReplyID)+"/reply", map[string]string{"text": d.Text}, &sent)
				return sent, err
			}}
			out, err := invoke(cmd.Context(), base, "reply", mods.ReplyInput{ID: args[0], Text: text})
			if err != nil {
				return err
			}
			return h.SaySent(cmd, "whoever sent it", out.(agentapi.SendResponse))
		},
	}
}

// orgSend sends to whoever of the org req names or selects, as the agent this command runs under, and says how it
// went to each.
func (h Host) orgSend(cmd *cobra.Command, m agentapi.Membership, req agentapi.SendRequest) error {
	req.Agent = h.CallerAgent(cmd.Context())
	sent, err := h.OrgClient(cmd, m).Send(cmd.Context(), req)
	if err != nil {
		return err
	}
	return h.SaySent(cmd, req.To, sent)
}

// orgSendWait sends to one org agent, then reads it until it has answered and
// settled, and prints the answer.
func (h Host) orgSendWait(cmd *cobra.Command, m agentapi.Membership, id, text, from string, timeout time.Duration) error {
	c := agentapi.Client{Membership: m}
	before, err := c.Read(cmd.Context(), id, agentapi.ReadOptions{Last: 1})
	if err != nil {
		return err
	}
	if err := h.orgSend(cmd, m, agentapi.SendRequest{To: id, Text: text, From: from}); err != nil {
		return err
	}
	return h.OrgWaitReply(cmd, c, id, text, before.Cursor, 0, timeout, cmd.OutOrStdout())
}
