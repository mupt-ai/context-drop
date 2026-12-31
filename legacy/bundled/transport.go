package bundled

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
	"contextdrop.dev/context-drop/legacy/client/local"
	"github.com/spf13/cobra"
)

// LocalSend delivers text to a session on this machine as the agent this command runs under, if it
// runs under one, and tells the org's console, as `send` does.
func (h Host) LocalSend(ctx context.Context, m agentapi.Membership, session, text string) (agentapi.SendResult, error) {
	env, providers, idx, err := h.Discover(ctx)
	if err != nil {
		return agentapi.SendResult{}, err
	}
	target, err := idx.Resolve(session)
	if err != nil {
		return agentapi.SendResult{}, err
	}
	var opts agents.SendOptions
	me, selfErr := agents.Self(ctx, env, idx, h.SelfPID())
	if selfErr == nil {
		opts.ReplyTo = me.ID
	}
	at := time.Now()
	got, _, err := agents.Send(ctx, env, providers, idx, target, text, opts)
	if selfErr == nil {
		h.ReportSent(ctx, me, "send", text, "", []Outcome{{target, got.Delivery, at, err}})
	}
	if err != nil {
		return agentapi.SendResult{}, err
	}
	return agentapi.SendResult{ID: m.Machine + "/" + target.ID, Delivered: true, Via: got.Delivery}, nil
}

// OrgMember is the person, group, or hire of the org that goes by a name, before any session here that does. It is nil
// when none does, for what is no name, such as an agent's ID, and on a machine in no org.
func (h Host) OrgMember(ctx context.Context, name string) (*agentapi.Listed, error) {
	m, isJoined, err := h.Joined()
	if err != nil || !isJoined || !agentapi.MayBeName(name) {
		return nil, err
	}
	page, err := (agentapi.Client{Membership: m}).ListView(ctx, agentapi.ListQuery{Selector: agentapi.Selector{ID: name}})
	if err != nil {
		return nil, fmt.Errorf("could not ask the org who %s is, so name a session here by its ID: %w", name, err)
	}
	if len(page.Members) == 0 {
		return nil, nil
	}
	return &page.Members[0], nil
}

// AgentCalled is what names an agent for ask, or for a read: its full ID in place of a hire's name or the ID the API
// gives it, and any other target as it is. A person or a group is no agent, and is returned as who.
func (h Host) AgentCalled(ctx context.Context, target string) (id string, who *agentapi.Listed, err error) {
	who, err = h.OrgMember(ctx, target)
	if err != nil || who == nil {
		return target, nil, err
	}
	if who.Kind == agentapi.KindPerson || who.Kind == agentapi.KindGroup {
		return target, who, nil
	}
	return who.ID, nil, nil
}

// errNotAsked refuses a question for a person or a group.
func errNotAsked(target string) error {
	return fmt.Errorf("ask is for agents, whose copy answers: send %s the question, and the answer comes back to the agent that sent it", target)
}

// LocalAsk answers a question about a session on this machine from its transcript, as the agent this
// command runs under, if it runs under one, and tells the org's console, as `ask` does.
func (h Host) LocalAsk(ctx context.Context, session, question, from string) (string, error) {
	env, providers, idx, err := h.Discover(ctx)
	if err != nil {
		return "", err
	}
	s, err := idx.Resolve(session)
	if err != nil {
		return "", err
	}
	opts := agents.SendOptions{From: from}
	me, selfErr := agents.Self(ctx, env, idx, h.SelfPID())
	if selfErr == nil {
		opts.ReplyTo = me.ID
	}
	answer, err := agents.Ask(ctx, env, providers, s, question, opts)
	if selfErr == nil {
		h.ReportSent(ctx, me, "ask", question, answer, []Outcome{{Session: s, Err: err}})
	}
	return answer, err
}

// OrgWaitReply reads an org agent, from after the cursor (empty: from its start), until it has answered
// text and settled, and prints the answer to w. prior is how many entries held text before it was sent.
func (h Host) OrgWaitReply(cmd *cobra.Command, c agentapi.Client, id, text, after string, prior int, timeout time.Duration, w io.Writer) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
	defer cancel()
	unchanged, last := 0, -1
	for {
		res, err := c.Read(ctx, id, agentapi.ReadOptions{All: true, After: after})
		var perr *agentapi.Error
		if errors.As(err, &perr) && perr.Code == "not_found" {
			return fmt.Errorf("%s is no longer live", id)
		}
		if err == nil {
			if len(res.Entries) == last {
				unchanged++
			} else {
				unchanged, last = 0, len(res.Entries)
			}
			status := res.Agent.Status
			settled := status == "idle" || status == "blocked" || (status == "unknown" && unchanged >= 3)
			if reply, ok := local.ReplyAfter(res.Entries, text, prior); ok && settled {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s is %s\n", id, status)
				h.PrintEntries(w, reply)
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out after %s waiting for %s to answer", timeout, id)
		case <-time.After(h.WaitEvery):
		}
	}
}
