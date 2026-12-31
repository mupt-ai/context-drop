package bundled

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/mods"
)

func (h Host) askTool(ctx context.Context, client agentapi.Client, args json.RawMessage) (any, error) {
	base := mods.Base{Ask: func(ctx context.Context, in agentapi.AskRequest) (agentapi.AskResult, error) {
		var empty agentapi.AskResult
		id, who, err := h.AgentCalled(ctx, in.ID)
		if err != nil {
			return empty, err
		}
		if who != nil || agentapi.IsPeopleTarget(id) {
			return empty, errNotAsked(id)
		}
		in.ID = id
		if session, ok := h.OnThisMachine(client.Membership, in.ID); ok {
			answer, err := h.LocalAsk(ctx, session, in.Question, "")
			return agentapi.AskResult{ID: id, Answer: answer}, err
		}
		return client.Ask(ctx, agentapi.AskRequest{ID: in.ID, Question: in.Question, Agent: h.CallerAgent(ctx)})
	}}
	out, err := base.Call(ctx, "base:ask", args, 0)
	if err != nil {
		return nil, err
	}
	return out.(agentapi.AskResult).Answer, nil
}

func (h Host) membersTool(ctx context.Context, client agentapi.Client, args json.RawMessage) (any, error) {
	var in struct {
		agentapi.Selector
		Owner string `json:"owner"`
	}
	_ = json.Unmarshal(args, &in)
	page, err := client.ListView(ctx, agentapi.ListQuery{Selector: in.Selector, Owner: in.Owner, View: agentapi.View{All: true},
		Here: h.Mine(ctx, client.Membership, in.Selector)})
	if err != nil {
		return nil, err
	}
	return page.Members, nil
}
func (h Host) readTool(ctx context.Context, client agentapi.Client, args json.RawMessage) (any, error) {
	var in struct {
		ID string `json:"id"`
		agentapi.ReadOptions
	}
	_ = json.Unmarshal(args, &in)
	// A session on this machine is read here, as the CLI reads it, whether or not the org can.
	id, who, err := h.AgentCalled(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if who != nil {
		return nil, fmt.Errorf("%s is a %s, and read is for agents: what is sent to you arrives as your next prompt", in.ID, who.Kind)
	}
	var res agentapi.ReadResult
	if session, ok := h.OnThisMachine(client.Membership, id); ok {
		res, err = h.OrgRead(ctx, client.Membership, client.Machine, session, in.ReadOptions)
	} else {
		res, err = client.Read(ctx, id, in.ReadOptions)
	}
	if err != nil {
		return nil, err
	}
	// The text `read` prints, which keeps a busy agent's tool calls to a line each.
	var b strings.Builder
	h.PrintReadHeader(&b, res.Agent.ID, res.Agent.Kind, res.Agent.Status, res.Agent.Cwd)
	h.PrintEntries(&b, res.Entries)
	fmt.Fprintf(&b, "\n(cursor: %s; pass it as after= to read only newer entries)\n", res.Cursor)
	return b.String(), nil
}
func (h Host) sendTool(ctx context.Context, client agentapi.Client, args json.RawMessage) (any, error) {
	var in struct{ ID, Text string }
	_ = json.Unmarshal(args, &in)
	var local bool
	base := mods.Base{Deliver: func(ctx context.Context, d mods.Delivery) (agentapi.SendResponse, error) {
		id, who, err := h.AgentCalled(ctx, d.Address())
		if err != nil {
			return agentapi.SendResponse{}, err
		}
		if session, ok := h.OnThisMachine(client.Membership, id); ok && who == nil {
			local = true
			result, err := h.LocalSend(ctx, client.Membership, session, d.Text)
			return agentapi.SendResponse{Results: []agentapi.SendResult{result}}, err
		}
		return client.Send(ctx, agentapi.SendRequest{To: d.Address(), Text: d.Text, Agent: h.CallerAgent(ctx)})
	}}
	out, err := invoke(ctx, base, "send", agentapi.SendRequest{To: in.ID, Text: in.Text})
	if err != nil {
		return nil, err
	}
	if local {
		return out.(agentapi.SendResponse).Results[0], nil
	}
	return out, nil
}
