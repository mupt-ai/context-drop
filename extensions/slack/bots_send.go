package slack

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

// ── sending as a bot ────────────────────────────────────────────────────────

// botFor is the installed, active bot an agent speaks through, with its token.
func (e *Ext) botFor(org, agent string) (Bot, string, bool) {
	if agent == "" {
		return Bot{}, "", false
	}
	st, err := e.get(org)
	if err != nil {
		return Bot{}, "", false
	}
	for _, b := range st.Bots {
		if b.Agent == agent && !b.Archived && b.TokenSealed != "" {
			tok, err := e.unseal(b.TokenSealed)
			return b, tok, err == nil
		}
	}
	return Bot{}, "", false
}

// botOfMachine is the installed bot of the hire that machine is, with its token.
func (e *Ext) botOfMachine(org, machine string) (Bot, string, bool) {
	if machine == "" {
		return Bot{}, "", false
	}
	st, err := e.get(org)
	if err != nil {
		return Bot{}, "", false
	}
	for _, b := range st.Bots {
		if m, _, ok := pool.SplitID(b.Agent); ok && m == machine && !b.Archived && b.TokenSealed != "" {
			tok, err := e.unseal(b.TokenSealed)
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
func (e *Ext) sendAsBot(ctx context.Context, org string, b Bot, tok, target, text, agent string) (pool.SendResult, *pool.Error) {
	cl := Client{Token: tok, Base: e.API}
	var conv conversation
	var err error
	if strings.HasPrefix(strings.TrimSpace(target), "@") {
		// The bot's DM with a person is its own, not the org app's.
		var id string
		if id, _, err = e.findUser(ctx, cl, org, strings.TrimSpace(target)); err == nil {
			var raw json.RawMessage
			if raw, err = cl.Call(ctx, "conversations.open", map[string]any{"users": id}); err == nil {
				var out struct {
					Channel struct {
						ID string `json:"id"`
					} `json:"channel"`
				}
				err = json.Unmarshal(raw, &out)
				conv = conversation{channel: out.Channel.ID, dm: true}
			}
		}
	} else {
		conv, err = e.resolve(ctx, cl, org, target)
	}
	if err != nil {
		return pool.SendResult{}, asPoolError(err)
	}
	// A hire posts only where it was given or its bot was invited, through its bot as through
	// the app, and in a thread under a message it overheard where its bot was invited.
	if machine, _, ok := pool.SplitID(agent); ok {
		reach := e.reachOf(org, conv, false)
		reach.Overheard = e.overheardThread(org, b.AppID, conv.channel, conv.thread, agent)
		err := e.shost.MayReach(ctx, org, machine, reach)
		if err != nil && !conv.dm && memberOf(ctx, cl, conv.channel) {
			reach.Member = true
			err = e.shost.MayReach(ctx, org, machine, reach)
		}
		if err != nil {
			return pool.SendResult{}, pool.Errorf("forbidden", "%v", err)
		}
	}
	args := map[string]any{"channel": conv.channel, "text": text, "unfurl_links": false, "unfurl_media": false}
	if conv.thread != "" {
		args["thread_ts"] = conv.thread
	}
	raw, err := cl.Call(ctx, "chat.postMessage", args)
	var se *Error
	if errors.As(err, &se) && se.Code == "not_in_channel" && strings.HasPrefix(conv.channel, "C") {
		if _, jerr := cl.Call(ctx, "conversations.join", map[string]any{"channel": conv.channel}); jerr == nil {
			raw, err = cl.Call(ctx, "chat.postMessage", args)
		}
	}
	if err != nil {
		return pool.SendResult{}, asPoolError(err)
	}
	var posted struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	}
	if err := json.Unmarshal(raw, &posted); err != nil {
		return pool.SendResult{}, pool.Errorf("internal", "%v", err)
	}
	root := conv.thread
	if root == "" {
		root = posted.TS
	}
	if err := e.botRoute(org, b.AppID, posted.Channel, root, agent); err != nil {
		e.log().Warn("slack bot route", "err", err)
	}
	e.echo(ctx, org, posted.Channel, conv.thread, posted.TS, agent, text, "")
	return pool.SendResult{ID: ref(posted.Channel, root), Delivered: true, Via: Name, TS: posted.TS}, nil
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
