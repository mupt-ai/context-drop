package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"contextdrop.dev/context-drop/extensionapi"
)

type route struct {
	Channel, Message, Agent, App string
	At                           time.Time
}

const (
	maxRoutes = 512
	routeTTL  = 7 * 24 * time.Hour
)

func target(channel, message string) string { return prefix + channel + "/" + message }

func (e *Ext) CallTool(ctx context.Context, c extensionapi.Caller, tool string, args json.RawMessage) (string, error) {
	if tool != postTool {
		return "", extensionapi.Errorf("not_found", "unknown Discord tool %q", tool)
	}
	if c.Mod != "" || c.ReplyTo == "" || !strings.HasPrefix(c.ReplyTo, c.Machine+"/") || !e.host.AsApp(c.Org, c.ReplyTo) {
		return "", extensionapi.Errorf("forbidden", "only a hire can use %s", postTool)
	}
	var in struct{ To, Text string }
	if err := json.Unmarshal(args, &in); err != nil {
		return "", extensionapi.Errorf("bad_request", "expected to and text")
	}
	res, perr := e.Send(ctx, c, in.To, in.Text, e.host.AgentName(c.Org, c.ReplyTo), c.ReplyTo)
	if perr != nil {
		return "", perr
	}
	return "Posted to " + res.ID, nil
}

func (e *Ext) Send(ctx context.Context, c extensionapi.Caller, to, text, from, replyTo string) (extensionapi.SendResult, *extensionapi.Error) {
	var zero extensionapi.SendResult
	channel, parent, reply := strings.Cut(strings.TrimPrefix(to, prefix), "/")
	if !e.Owns(to) || !id(channel) || (reply && !id(parent)) || strings.TrimSpace(text) == "" {
		return zero, extensionapi.Errorf("bad_request", "send text to discord:CHANNEL_ID or discord:CHANNEL_ID/MESSAGE_ID")
	}
	if !c.May(Name) {
		return zero, extensionapi.Errorf("forbidden", "mod requires the discord capability")
	}
	st, err := e.get(c.Org)
	if err != nil {
		return zero, extensionapi.Errorf("unavailable", "cannot read Discord settings")
	}
	g := st.channel(channel)
	var bot *Ext
	var denied *extensionapi.Error
	if g != nil {
		bot, denied = e.sender(&st, g, c, channel)
	} else {
		bot, denied = e.dmReply(&st, c, channel, parent)
	}
	if denied != nil {
		return zero, denied
	}
	if c.Mod != "" || g == nil {
		replyTo = ""
	}
	label := strings.ReplaceAll(strings.Join(strings.Fields(from), " "), "`", "'")
	content := "**`" + label + "`** · " + text
	// Discord counts UTF-16 code units. Do not split one delivery across
	// multiple posts with partial success and different reply addresses.
	if len(utf16.Encode([]rune(content))) > 2000 {
		return zero, extensionapi.Errorf("bad_request", "Discord allows 2000 characters including the sender. Shorten the message or send an upload link.")
	}
	payload := map[string]any{
		"content": content, "allowed_mentions": map[string]any{"parse": []string{}, "replied_user": false},
		"flags": 4, // SUPPRESS_EMBEDS, including previews of private drop links
	}
	if reply {
		payload["message_reference"] = map[string]any{"message_id": parent, "channel_id": channel, "fail_if_not_exists": true}
	}
	body, _ := json.Marshal(payload)
	if err := bot.verify(ctx); err != nil {
		return zero, extensionapi.Errorf("unavailable", "%v", err)
	}
	var posted struct{ ID string }
	if err := bot.request(ctx, http.MethodPost, "/channels/"+channel+"/messages", bytes.NewReader(body), &posted); err != nil {
		return zero, extensionapi.Errorf("unavailable", "%v", err)
	}
	if !id(posted.ID) {
		return zero, extensionapi.Errorf("unavailable", "Discord did not return a message ID")
	}
	if replyTo != "" {
		var cur state
		err = e.host.Update(ctx, Name, c.Org, &cur, func() error {
			now := cur.channel(channel)
			if now == nil || !now.enabled() || now.Guild != g.Guild || !now.Since.Equal(g.Since) || now.Revision != g.Revision || (bot.agent != "" && !now.permits(bot.app, bot.agent, channel, "")) {
				return extensionapi.Errorf("refused", "Discord access changed")
			}
			now.Routes = remember(now.Routes, route{channel, posted.ID, replyTo, bot.app, time.Now().UTC()})
			return nil
		})
		if err != nil {
			return zero, extensionapi.Errorf("refused", "Discord posted %s but could not save its reply address. Do not resend.", posted.ID)
		}
	}
	return extensionapi.SendResult{ID: target(channel, posted.ID), Delivered: true, Via: Name, TS: posted.ID}, nil
}

func remember(routes []route, r route) []route {
	routes = slices.DeleteFunc(routes, func(r route) bool { return time.Since(r.At) > routeTTL })
	routes = append(routes, r)
	if len(routes) > maxRoutes {
		routes = routes[len(routes)-maxRoutes:]
	}
	return routes
}

// A mod inherits its initiating machine's constraints. A hire
// never falls back to the org bot after losing its own grants.
func (e *Ext) sender(st *state, g *install, c extensionapi.Caller, ch string) (*Ext, *extensionapi.Error) {
	denied := extensionapi.Errorf("forbidden", "Discord channel is not enabled for this caller")
	if !g.enabled() || !e.ownsGuild(c.Org, g.Guild) {
		return nil, denied
	}
	machine := c.Machine
	if c.Mod != "" {
		machine = c.OriginMachine
	}
	agent, _, err := e.identity(c.Org, machine)
	if err != nil || (c.ReplyTo != "" && agent != "" && c.ReplyTo != agent) {
		return nil, denied
	}
	bot := e
	if agent != "" {
		if dedicated := e.bot(c.Org, agent); dedicated != nil {
			if !dedicated.current(st.bound(agent)) {
				return nil, denied
			}
			bot = dedicated
		} else if e.sharedAgent(c.Org, g, ch) != agent || st.bound(agent) != nil {
			return nil, denied
		}
		if !g.permits(bot.app, agent, ch, "") {
			return nil, denied
		}
	}
	// Settings supplied by the CLI can retain the qualified Discord
	// target, while the console stores the resolved numeric ID.
	reach := extensionapi.Reach{Kind: Name, Tool: postTool, Channel: ch}
	if err := e.host.MayReach(c.Org, machine, reach); err != nil {
		reach.Channel = prefix + ch
		if agent == "" || e.host.MayReach(c.Org, machine, reach) != nil {
			return nil, extensionapi.Errorf("forbidden", "%v", err)
		}
	}
	return bot, nil
}

func (e *Ext) dmReply(st *state, c extensionapi.Caller, ch, parent string) (*Ext, *extensionapi.Error) {
	denied := extensionapi.Errorf("forbidden", "no active Discord reply address")
	if c.Mod != "" || parent == "" || c.ReplyTo == "" {
		return nil, denied
	}
	b := st.bound(c.ReplyTo)
	bot := e.bot(c.Org, c.ReplyTo)
	machine, _, _ := strings.Cut(c.ReplyTo, "/")
	if machine != c.Machine || bot == nil || !bot.current(b) || !b.Active || b.Owner == "" {
		return nil, denied
	}
	for _, r := range b.DMs {
		if r.Channel == ch && r.Message == parent && time.Since(r.At) <= routeTTL && e.host.MayReach(c.Org, machine, extensionapi.Reach{Kind: Name, Tool: postTool, Channel: ch, Member: true}) == nil {
			return bot, nil
		}
	}
	return nil, denied
}

type user struct {
	ID          string
	Username    string
	Bot, System bool
}

type message struct {
	ID, Content string
	Type        int
	Guild       string `json:"guild_id"`
	Channel     string `json:"channel_id"`
	Webhook     string `json:"webhook_id"`
	Author      user
	Mentions    []user
	Reference   *reference `json:"message_reference"`
}

type reference struct {
	Guild   string `json:"guild_id"`
	Channel string `json:"channel_id"`
	Message string `json:"message_id"`
	Type    int
}

// Filter on the Gateway reader before doing any database work. Discord can
// redact content when a human replies with mention notifications turned off.
func (e *Ext) addressed(m message) bool {
	return id(m.Channel) && id(m.ID) && id(m.Author.ID) &&
		!m.Author.Bot && !m.Author.System && m.Author.ID != e.app && m.Webhook == "" &&
		(m.Type == 0 || m.Type == 19) && strings.TrimSpace(m.Content) != "" &&
		((m.Guild == "" && e.agent != "") || (id(m.Guild) && slices.ContainsFunc(m.Mentions, func(u user) bool { return u.ID == e.app })))
}

func (e *Ext) deliver(ctx context.Context, m message) {
	if !e.addressed(m) {
		return
	}
	if m.Guild == "" {
		e.deliverDM(ctx, m)
		return
	}
	org, ok, err := e.host.Owner(Name, m.Guild)
	if err != nil || !ok || (e.agent != "" && e.org != org) {
		return
	}
	st, err := e.get(org)
	if err != nil {
		return
	}
	if e.agent == "" && m.Type == 0 && m.Reference == nil && e.text(m) == "request access" {
		if g := st.guild(m.Guild); g != nil {
			e.nominate(ctx, org, g, m)
		}
		return
	}
	g := st.channel(m.Channel)
	if g == nil || g.Guild != m.Guild || !slices.Contains(g.Users, m.Author.ID) {
		return
	}
	agent, owner := e.agent, ""
	if e.agent != "" {
		b := st.byApp(e.app)
		if !e.current(b) || !g.permits(e.app, agent, m.Channel, m.Author.ID) || (b.Owner != "" && b.User != m.Author.ID) {
			return
		}
		owner = b.Owner
	}
	if m.Type == 19 {
		ref := m.Reference
		if ref == nil || ref.Type != 0 || ref.Channel != m.Channel || (ref.Guild != "" && ref.Guild != m.Guild) {
			return
		}
		agent = ""
		for _, r := range g.Routes {
			if r.App == e.app && r.Channel == m.Channel && r.Message == ref.Message && time.Since(r.At) <= routeTTL {
				agent = r.Agent
				break
			}
		}
		if agent == "" || (e.agent != "" && e.agent != agent) {
			return
		}
	} else if m.Reference != nil {
		return
	} else if e.agent == "" {
		agent = e.sharedAgent(org, g, m.Channel)
		if agent == "" || !g.permits(e.app, agent, m.Channel, m.Author.ID) {
			return
		}
	}
	machine, _, _ := strings.Cut(agent, "/")
	full, _, err := e.identity(org, machine)
	if err != nil || (full != "" && full != agent) {
		return
	}
	if e.agent == "" && full != "" {
		front := e.sharedAgent(org, g, m.Channel)
		if front != agent || e.bot(org, agent) != nil || st.bound(agent) != nil || !g.permits(e.app, agent, m.Channel, m.Author.ID) {
			return
		}
	}
	e.forward(ctx, org, agent, owner, m)
}

func (e *Ext) deliverDM(ctx context.Context, m message) {
	st, err := e.get(e.org)
	b := st.byApp(e.app)
	if err != nil || !e.current(b) || !b.Active || b.Owner == "" || b.User != m.Author.ID {
		return
	}
	// Even a verified owner cannot authorize an arbitrary channel as a DM.
	var ch struct {
		ID         string
		Type       int
		Recipients []user
	}
	if err := e.request(ctx, http.MethodGet, "/channels/"+m.Channel, nil, &ch); err != nil || ch.ID != m.Channel || ch.Type != 1 || len(ch.Recipients) != 1 || ch.Recipients[0].ID != b.User {
		return
	}
	e.forward(ctx, e.org, e.agent, b.Owner, m)
}

// A channel wildcard also makes the host's user reach check succeed
// for owner-only agents. Refuse ambiguous grants at setup and delivery.
func (e *Ext) checkOrgAudience(org, machine, user string) error {
	r := extensionapi.Reach{Kind: Name, Tool: postTool}
	if e.host.MayReach(org, machine, r) == nil {
		return extensionapi.Errorf("forbidden", "use explicit channels instead of all for Discord messaging")
	}
	r.User = user
	if err := e.host.MayReach(org, machine, r); err != nil {
		return extensionapi.Errorf("forbidden", "enable message_discord and configure ownerMachine for an owner-only bot: %v", err)
	}
	return nil
}

func (e *Ext) text(m message) string {
	return strings.TrimSpace(strings.NewReplacer("<@"+e.app+">", "", "<@!"+e.app+">", "").Replace(m.Content))
}

func (e *Ext) forward(ctx context.Context, org, agent, owner string, m message) {
	machine, _, ok := strings.Cut(agent, "/")
	if !ok {
		return
	}
	hired := e.host.AsApp(org, agent)
	if owner == "" && hired {
		if e.checkOrgAudience(org, machine, m.Author.ID) != nil {
			return
		}
	} else if e.host.MayReach(org, machine, extensionapi.Reach{Kind: Name, Tool: postTool, User: m.Author.ID, UserMachine: e.ownerMachine}) != nil {
		return
	}
	text := e.text(m)
	if text == "" {
		return
	}
	// Every bot a message mentions hears it. It is still one message.
	ctx = extensionapi.WithMessage(ctx, target(m.Channel, m.ID))
	tool := "send"
	if hired {
		tool = postTool
	}
	location := "in server " + m.Guild
	identity := "unlinked"
	if owner != "" {
		ctx = extensionapi.WithRequester(ctx, owner)
		identity = "linked owner"
	}
	if m.Guild == "" {
		location = "in a private DM"
		var cur state
		if err := e.host.Update(ctx, Name, org, &cur, func() error {
			b := cur.byApp(e.app)
			if b == nil || !b.Active || b.Agent != agent || b.Owner != owner || b.User != m.Author.ID {
				return extensionapi.Errorf("refused", "Discord account changed")
			}
			// A replay must not extend an existing address's lifetime.
			if slices.ContainsFunc(b.DMs, func(r route) bool { return r.Message == m.ID }) {
				return nil
			}
			b.DMs = remember(b.DMs, route{m.Channel, m.ID, agent, e.app, time.Now().UTC()})
			return nil
		}); err != nil {
			return
		}
	}
	// Save the reply address before consuming the event. If storage is
	// temporarily unavailable a Gateway replay can still deliver the DM.
	if !e.host.Once(Name, e.app+"/"+m.ID) {
		return
	}
	if m.Guild != "" {
		e.host.Reached(org, agent, m.Channel)
	}
	prompt := fmt.Sprintf("Discord user %s (%s) %s. Reply with %s using this target.\nchannel: %s\n\n%s", m.Author.ID, identity, location, tool, target(m.Channel, m.ID), text)
	if perr := e.host.Deliver(ctx, org, agent, extensionapi.WithStyle(prompt, e.host.Style(org)), "Discord user "+m.Author.ID); perr != nil {
		e.host.Log().Warn("Discord delivery failed", "org", org, "code", perr.Code)
	}
}
