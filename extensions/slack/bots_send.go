package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// botFor is the installed, active bot an agent speaks through, with its token.
func (e *Ext) botFor(org, agent string) (Bot, string, bool) {
	return e.speakingBot(org, func(a string) bool { return a != "" && a == agent })
}

// botOfMachine is the installed bot of the hire that machine is, with its token.
func (e *Ext) botOfMachine(org, machine string) (Bot, string, bool) {
	return e.speakingBot(org, func(a string) bool {
		m, _, ok := agentapi.SplitID(a)
		return ok && m == machine
	})
}

// speakingBot returns the first installed, active bot whose agent speaksFor accepts, with its token.
func (e *Ext) speakingBot(org string, speaksFor func(agent string) bool) (Bot, string, bool) {
	st, _ := e.get(org)
	for _, b := range st.Bots {
		if speaksFor(b.Agent) && !b.Archived && b.TokenSealed != "" {
			tok, err := e.host.Unseal(b.TokenSealed)
			return b, tok, err == nil
		}
	}
	return Bot{}, "", false
}

// memberOf reports whether the bot cl speaks as is a member of channel, as Slack says: someone invited
// it there. A DM or a name that is no channel's is not one.
func memberOf(ctx context.Context, cl Client, channel string) bool {
	if !strings.HasPrefix(channel, "C") && !strings.HasPrefix(channel, "G") {
		return false
	}
	raw, err := cl.Get(ctx, "conversations.info", url.Values{"channel": {channel}})
	if err != nil {
		return false
	}
	var out struct {
		Channel struct {
			IsMember bool `json:"is_member"`
		} `json:"channel"`
	}
	return json.Unmarshal(raw, &out) == nil && out.Channel.IsMember
}

// sendAsBot posts as the agent's own bot: its own name and picture, its own DMs and threads.
func (e *Ext) sendAsBot(ctx context.Context, org, recipient string, b Bot, tok, target, text, agent string) (agentapi.SendResult, *agentapi.Error) {
	cl := Client{Token: tok, Base: e.API}
	conv, err := e.resolveFor(ctx, cl, org, target, b.AppID)
	if err != nil {
		return agentapi.SendResult{}, asPoolError(err)
	}
	// A hire posts only where it was given or its bot was invited, through its bot as through
	// the app, and in a thread under a message it overheard where its bot was invited.
	if machine, _, ok := agentapi.SplitID(agent); ok {
		reach := reachOf(conv, false)
		reach.User = "" // check existing grants first, including conversations where the person wrote
		reach.Overheard = e.overheardThread(org, b.AppID, conv.channel, conv.thread, agent)
		err := e.host.MayReach(org, machine, reach)
		// Only a named teammate can qualify for first contact. Check the bot's actual
		// DM peer and current org link, even for a cached conversation.
		if err != nil && recipient != "" && conv.dm && userID.MatchString(conv.user) &&
			target == "@"+conv.user && channelID.MatchString(conv.channel) && strings.HasPrefix(conv.channel, "D") &&
			dmPeer(ctx, cl, conv.channel) == conv.user && e.host.LinkedPerson(org, target) == recipient {
			reach.User = conv.user
			err = e.host.MayReach(org, machine, reach)
		}
		if err != nil && !conv.dm && memberOf(ctx, cl, conv.channel) {
			reach.Member = true
			err = e.host.MayReach(org, machine, reach)
		}
		if err != nil {
			return agentapi.SendResult{}, agentapi.Errorf("forbidden", "%v", err)
		}
	}
	args := map[string]any{"channel": conv.channel, "text": text, "unfurl_links": false, "unfurl_media": false}
	if conv.thread != "" {
		args["thread_ts"] = conv.thread
	}
	at, err := post(ctx, cl, args)
	if err != nil {
		return agentapi.SendResult{}, asPoolError(err)
	}
	e.clearTypingSend(ctx, org, b.AppID, cl, conv.channel, conv.thread, conv.dm, agent)
	root := cmp.Or(conv.thread, at.TS)
	if err := e.botRoute(org, b.AppID, at.Channel, root, agent); err != nil {
		e.host.Log().Warn("slack bot route", "err", err)
	}
	e.rememberParent(ctx, cl, org, b.TeamID, b.AppID, agent, conv, at, text)
	e.echo(ctx, org, at.Channel, conv.thread, at.TS, agent, text, "")
	return agentapi.SendResult{ID: ref(at.Channel, root), Delivered: true, Via: Name, TS: at.TS}, nil
}

// botRoute remembers a thread a bot is in, so replies there reach its agent.
func (e *Ext) botRoute(org, app, channel, ts, agent string) error {
	now := time.Now().UTC()
	return e.update(org, func(st *state) error {
		for i, r := range st.Routes {
			if r.App == app && r.Channel == channel && r.TS == ts {
				st.Routes[i].Agents, st.Routes[i].At = []string{agent}, now
				return nil
			}
		}
		st.Routes = append(st.Routes, Route{Org: org, App: app, Channel: channel, TS: ts, Agents: []string{agent}, At: now})
		return nil
	})
}

// overheardRoute puts a bot in the thread under a message its agent overheard, unless it is in it already.
func (e *Ext) overheardRoute(org, app, channel, ts, agent string) error {
	now := time.Now().UTC()
	return e.update(org, func(st *state) error {
		if slices.ContainsFunc(st.Routes, func(r Route) bool { return r.App == app && r.Channel == channel && r.TS == ts }) {
			return nil
		}
		st.Routes = append(st.Routes, Route{Org: org, App: app, Channel: channel, TS: ts, Agents: []string{agent}, At: now, Overheard: true})
		return nil
	})
}

// overheardThread says a bot is in a thread for its agent because the agent overheard the message at its top.
func (e *Ext) overheardThread(org, app, channel, ts, agent string) bool {
	if ts == "" {
		return false
	}
	st, err := e.get(org)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(st.Routes, func(r Route) bool {
		return r.App == app && r.Channel == channel && r.TS == ts && r.Overheard && slices.Contains(r.Agents, agent) && time.Since(r.At) < routeTTL
	})
}

func (e *Ext) botRouted(org, app, channel, ts string) bool {
	st, err := e.get(org)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(st.Routes, func(r Route) bool {
		return r.App == app && r.Channel == channel && r.TS == ts && time.Since(r.At) < routeTTL
	})
}
