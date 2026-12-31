package hires

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"contextdrop.dev/context-drop/mods/hires/hireapi"
)

// Front implements sdk.Fronter: what people say to the app goes to the org's front hire.
func (e *Ext) Front(org string, _ sdk.Sender) (string, bool) {
	if !e.ready {
		return "", false
	}
	// Routing a private message cannot use a stale destination.
	st, err := e.all(org)
	if err != nil {
		return "", false
	}
	for _, c := range st.Agents {
		if c.Front {
			return c.id(org), true
		}
	}
	return "", false
}

// AsApp implements sdk.Fronter: hires post as the org's app itself.
func (e *Ext) AsApp(org, agent string) bool {
	if !e.ready {
		return false
	}
	machine, _, ok := agentapi.SplitID(agent)
	if !ok || !agentapi.IsAgentMachine(machine) {
		return false
	}
	c := e.recent(org).Agents[strings.TrimPrefix(machine, agentapi.AgentPrefix)]
	return c != nil && agent == c.id(org)
}

// Address implements sdk.Addresser: agent-<name> is the hire that has the name now, and a
// full ID only the one it was made for. Neither reaches one that is gone, nor another made under its name since.
func (e *Ext) Address(org, address string) (string, bool, *agentapi.Error) {
	machine, session, full := agentapi.SplitID(address)
	if !full {
		machine = address
	}
	if !e.ready || !agentapi.IsAgentAddress(machine) {
		return "", false, nil
	}
	gone := agentapi.Errorf("not_found", "no agent %s in the org", address)
	find := e.lookup
	if full {
		find = e.get
	}
	c, err := find(org, strings.TrimPrefix(machine, agentapi.AgentPrefix))
	switch {
	case errors.Is(err, errNoAgent):
		return "", true, gone
	case err != nil:
		return "", true, agentapi.Errorf("internal", "%v", err)
	case full && session != c.session(org):
		return "", true, gone
	}
	return c.id(org), true, nil
}

// Reached implements sdk.Fronter: a hire may answer where it was asked, whatever channels it was
// given. This is told as a message is handed to it, before it can answer, and never of ones the app turned away.
func (e *Ext) Reached(org, agent, channel string) {
	machine, _, ok := agentapi.SplitID(agent)
	if !e.ready || channel == "" || !ok || !agentapi.IsAgentMachine(machine) {
		return
	}
	name := strings.TrimPrefix(machine, agentapi.AgentPrefix)
	if c := e.recent(org).Agents[name]; c == nil || c.id(org) != agent || slices.Contains(c.Convos, channel) {
		return
	}
	err := e.update(org, name, func(c *hire) error {
		if c.id(org) != agent {
			return errNoChange // another, made under the name since
		}
		c.Convos = append(slices.DeleteFunc(c.Convos, func(ch string) bool { return ch == channel }), channel)
		if len(c.Convos) > maxConvos {
			c.Convos = c.Convos[len(c.Convos)-maxConvos:]
		}
		return nil
	})
	if err != nil {
		e.host.Log().Warn("hire", "org", org, "err", err)
	}
	e.forget(org)
}

// Listeners implements sdk.Overhearer: a hire may hear what people say in the channels it
// was given and may read, when it has a prompt to say what is relevant to it. What its own bot heard, in a
// channel someone invited the bot to, only it may hear, whether or not it was given the channel.
func (e *Ext) Listeners(org string, from sdk.Sender) []sdk.Listener {
	if !e.ready || from.Channel == "" {
		return nil
	}
	st := e.recent(org)
	var out []sdk.Listener
	for _, n := range sortedKeys(st.Agents) {
		c := st.Agents[n]
		switch {
		case from.Invited != "" && from.Invited != c.id(org):
		case strings.TrimSpace(c.Prompt) == "", from.ReadTool != "" && !e.agentHas(context.Background(), org, *c, from.ReadTool):
		case from.Invited == "" && !slices.Contains(c.Channels, hireapi.All) && !slices.Contains(c.Channels, from.Channel):
		default:
			out = append(out, sdk.Listener{Agent: c.id(org), Name: n, Prompt: c.Prompt})
		}
	}
	return out
}

// MayReach implements sdk.Limiter: a hire posts in and reads only the channels it was given
// or someone invited its own bot to, the conversations people reached it in, and DMs, and posts in the thread
// under a message its own bot overheard.
func (e *Ext) MayReach(org, machine string, r sdk.Reach) error {
	if !e.ready || !agentapi.IsAgentMachine(machine) || r.Kind == "" {
		return nil
	}
	name := strings.TrimPrefix(machine, agentapi.AgentPrefix)
	c, err := e.get(org, name)
	if err != nil {
		return fmt.Errorf("%s is not a hire here", name)
	}
	tool := r.Tool
	if tool == "" {
		if r.Read {
			tool = "read_" + r.Kind
		} else {
			tool = hireapi.SendsTo + r.Kind
		}
	}
	switch {
	case !e.agentHas(context.Background(), org, c, tool):
		return fmt.Errorf("%s was not given %s", name, tool)
	case slices.Contains(c.Channels, hireapi.All), slices.Contains(c.Channels, r.Channel), slices.Contains(c.Convos, r.Channel):
		return nil
	case r.Member, r.User != "":
		return nil
	case r.Overheard && !r.Read:
		return nil
	}
	return fmt.Errorf("%s was not given channel %s: it posts and reads only in the channels it was given or its bot was invited to, and where people messaged it", name, r.Channel)
}
