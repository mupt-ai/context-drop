package hires

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// Front implements sdk.Fronter. A DM from a person goes to their own hire, when they have one;
// anything else said to the app goes to the org's front hire.
func (e *Ext) Front(org string, from sdk.Sender) (string, bool) {
	if !e.ready {
		return "", false
	}
	// Routing a private message cannot use a stale destination.
	st, err := e.all(org)
	if err != nil {
		return "", false
	}
	names := sortedKeys(st.Agents)
	if from.Person != "" && strings.HasPrefix(from.Channel, "D") {
		for _, n := range names {
			if c := st.Agents[n]; c.CreatorDM && c.Owner == from.Person {
				return c.id(org), true
			}
		}
	}
	for _, n := range names {
		if c := st.Agents[n]; c.Front && !c.CreatorEdits {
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
	machine, _, ok := pool.SplitID(agent)
	if !ok || !pool.IsAgentMachine(machine) {
		return false
	}
	c := e.recent(org).Agents[strings.TrimPrefix(machine, pool.AgentPrefix)]
	return c != nil && agent == c.id(org)
}

// Address implements sdk.Addresser: agent-<name> is the hire that has the name now, and a
// full ID only the one it was made for. Neither reaches one that is gone, nor another made under its name since.
func (e *Ext) Address(org, address string) (string, bool, *pool.Error) {
	machine, session, full := pool.SplitID(address)
	if !full {
		machine = address
	}
	if !e.ready || !pool.IsAgentAddress(machine) {
		return "", false, nil
	}
	gone := pool.Errorf("not_found", "no agent %s in the org", address)
	find := e.lookup
	if full {
		find = e.get
	}
	c, err := find(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	switch {
	case errors.Is(err, errNoAgent):
		return "", true, gone
	case err != nil:
		return "", true, pool.Errorf("internal", "%v", err)
	case full && session != c.session(org):
		return "", true, gone
	}
	return c.id(org), true, nil
}

// AgentOwners implements sdk.Keeper: a hire is the person's who made it, whether it works
// for them alone or for the whole org.
func (e *Ext) AgentOwners(org string) map[string]string {
	out := map[string]string{}
	if !e.ready {
		return out
	}
	st, err := e.all(org)
	if err != nil {
		return out
	}
	for _, c := range st.Agents {
		if c.Owner != "" {
			out[hireapi.Machine(c.Name)] = c.Owner
		}
	}
	return out
}

// PrivateTo implements sdk.Keeper: a hire whose history is private is read by its owner alone. It fails for one
// that is gone, since nobody can say whose it was.
func (e *Ext) PrivateTo(org, machine string) (string, error) {
	c, err := e.get(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	if err != nil || !c.PrivateHistory {
		return "", err
	}
	return c.Owner, nil
}

// Reached implements sdk.Fronter: a hire may answer where it was asked, whatever channels it was
// given. This is told as a message is handed to it, before it can answer, and never of ones the app turned away.
func (e *Ext) Reached(org, agent, channel string) {
	machine, _, ok := pool.SplitID(agent)
	if !e.ready || channel == "" || !ok || !pool.IsAgentMachine(machine) {
		return
	}
	name := strings.TrimPrefix(machine, pool.AgentPrefix)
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
// channel someone invited the bot to, only it may hear, whether or not it was given the channel. One that
// hears only its person hears only them.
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
		case c.People == hireapi.PeopleOwner && (from.Person == "" || c.Owner != from.Person):
		default:
			out = append(out, sdk.Listener{Agent: c.id(org), Name: n, Prompt: c.Prompt})
		}
	}
	return out
}

// MayReach implements sdk.Limiter: a hire posts in and reads only the channels it was given
// or someone invited its own bot to, the conversations people reached it in, and DMs with the people it may
// message, and posts in the thread under a message its own bot overheard.
func (e *Ext) MayReach(org, machine string, r sdk.Reach) error {
	if !e.ready || !pool.IsAgentMachine(machine) || r.Kind == "" {
		return nil
	}
	name := strings.TrimPrefix(machine, pool.AgentPrefix)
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
	case r.Member:
		return nil
	case r.Overheard && !r.Read:
		return nil
	case r.User != "" && c.People == hireapi.PeopleOrg:
		return nil
	case r.User != "" && r.Person != "" && c.Owner == r.Person:
		return nil
	case r.User != "":
		return fmt.Errorf("%s messages only %s directly, and user %s is not them", name, cmp.Or(c.OwnerName, "the person it works for"), r.User)
	}
	return fmt.Errorf("%s was not given channel %s: it posts and reads only in the channels it was given or its bot was invited to, and where people messaged it", name, r.Channel)
}
