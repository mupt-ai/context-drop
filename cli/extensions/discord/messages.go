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

	"contextdrop.dev/context-drop/extension"
)

type route struct {
	Channel, Message, Agent string
	At                      time.Time
}

const (
	maxRoutes = 512
	routeTTL  = 7 * 24 * time.Hour
)

func target(channel, message string) string { return prefix + channel + "/" + message }

func (e *Ext) CallTool(ctx context.Context, c extension.Caller, tool string, args json.RawMessage) (string, error) {
	if tool != postTool {
		return "", extension.Errorf("not_found", "unknown Discord tool %q", tool)
	}
	if c.Mod != "" || c.ReplyTo == "" || !e.host.AsApp(c.Org, c.ReplyTo) {
		return "", extension.Errorf("forbidden", "only a persistent agent can use %s", postTool)
	}
	var in struct{ To, Text string }
	if err := json.Unmarshal(args, &in); err != nil {
		return "", extension.Errorf("bad_request", "expected to and text")
	}
	res, perr := e.Send(ctx, c, in.To, in.Text, e.host.AgentName(c.Org, c.ReplyTo), c.ReplyTo)
	if perr != nil {
		return "", perr
	}
	return "Posted to " + res.ID, nil
}

func (e *Ext) Send(ctx context.Context, c extension.Caller, to, text, from, replyTo string) (extension.SendResult, *extension.Error) {
	var zero extension.SendResult
	channel, parent, reply := strings.Cut(strings.TrimPrefix(to, prefix), "/")
	if !e.Owns(to) || !id(channel) || (reply && !id(parent)) || strings.TrimSpace(text) == "" {
		return zero, extension.Errorf("bad_request", "send text to discord:CHANNEL_ID or discord:CHANNEL_ID/MESSAGE_ID")
	}
	if !c.May(Name) {
		return zero, extension.Errorf("forbidden", "mod requires the discord capability")
	}
	st, err := e.get(c.Org)
	if err != nil {
		return zero, extension.Errorf("unavailable", "cannot read Discord settings")
	}
	if !st.enabled() || !slices.Contains(st.Channels, channel) || !e.ownsGuild(c.Org, st.Guild) {
		return zero, extension.Errorf("forbidden", "Discord channel is not enabled for this org")
	}
	machine := c.Machine
	if c.Mod != "" {
		machine, replyTo = c.OriginMachine, ""
	}
	if err := e.host.MayReach(c.Org, machine, extension.Reach{Kind: Name, Tool: postTool, Channel: channel}); err != nil {
		return zero, extension.Errorf("forbidden", "%v", err)
	}

	label := strings.ReplaceAll(strings.Join(strings.Fields(from), " "), "`", "'")
	content := "**`" + label + "`** · " + text
	// Discord counts UTF-16 code units. Do not split one delivery across
	// multiple posts with partial success and different reply addresses.
	if len(utf16.Encode([]rune(content))) > 2000 {
		return zero, extension.Errorf("bad_request", "Discord allows 2000 characters including the sender. Shorten the message or send an upload link.")
	}
	payload := map[string]any{
		"content": content, "allowed_mentions": map[string]any{"parse": []string{}, "replied_user": false},
		"flags": 4, // SUPPRESS_EMBEDS, including previews of private drop links
	}
	if reply {
		payload["message_reference"] = map[string]any{"message_id": parent, "channel_id": channel, "fail_if_not_exists": true}
	}
	body, _ := json.Marshal(payload)
	var posted struct{ ID string }
	if err := e.request(ctx, http.MethodPost, "/channels/"+channel+"/messages", bytes.NewReader(body), &posted); err != nil {
		return zero, extension.Errorf("unavailable", "%v", err)
	}
	if !id(posted.ID) {
		return zero, extension.Errorf("unavailable", "Discord did not return a message ID")
	}
	if replyTo != "" {
		var cur install
		err = e.host.Update(ctx, Name, c.Org, &cur, func() error {
			if !cur.enabled() || cur.Guild != st.Guild || !cur.Since.Equal(st.Since) || !slices.Contains(cur.Channels, channel) {
				return extension.Errorf("refused", "Discord access changed")
			}
			cur.Routes = slices.DeleteFunc(cur.Routes, func(r route) bool { return time.Since(r.At) > routeTTL })
			cur.Routes = append(cur.Routes, route{channel, posted.ID, replyTo, time.Now().UTC()})
			if len(cur.Routes) > maxRoutes {
				cur.Routes = cur.Routes[len(cur.Routes)-maxRoutes:]
			}
			return nil
		})
		if err != nil {
			return zero, extension.Errorf("refused", "Discord posted %s but could not save its reply address. Do not resend.", posted.ID)
		}
	}
	return extension.SendResult{ID: target(channel, posted.ID), Delivered: true, Via: Name, TS: posted.ID}, nil
}

type user struct {
	ID          string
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
	return id(m.Guild) && id(m.Channel) && id(m.ID) && id(m.Author.ID) &&
		!m.Author.Bot && !m.Author.System && m.Author.ID != e.app && m.Webhook == "" &&
		(m.Type == 0 || m.Type == 19) && strings.TrimSpace(m.Content) != "" &&
		slices.ContainsFunc(m.Mentions, func(u user) bool { return u.ID == e.app })
}

func (e *Ext) deliver(ctx context.Context, m message) {
	org, ok, err := e.host.Owner(Name, m.Guild)
	if err != nil || !ok {
		return
	}
	st, err := e.get(org)
	if err != nil || st.Guild != m.Guild || !slices.Contains(st.Channels, m.Channel) || !slices.Contains(st.Users, m.Author.ID) {
		return
	}
	var agent string
	if m.Type == 19 {
		// Never redirect an expired reply, or a reply to a different agent, to the front.
		ref := m.Reference
		if ref == nil || ref.Type != 0 || ref.Channel != m.Channel || (ref.Guild != "" && ref.Guild != m.Guild) {
			return
		}
		for _, r := range st.Routes {
			if r.Channel == m.Channel && r.Message == ref.Message && time.Since(r.At) <= routeTTL {
				agent = r.Agent
				break
			}
		}
	} else if m.Reference == nil {
		agent, _ = e.host.Front(org, extension.Sender{Channel: m.Channel})
	}
	if agent == "" || !e.host.Once(Name, m.ID) {
		return
	}
	machine, _, ok := strings.Cut(agent, "/")
	if !ok || e.host.MayReach(org, machine, extension.Reach{Kind: Name, Tool: postTool, Channel: m.Channel, UnlinkedSender: true}) != nil {
		return
	}
	tool := "send"
	if e.host.AsApp(org, agent) {
		tool = postTool
	}
	text := strings.NewReplacer("<@"+e.app+">", "", "<@!"+e.app+">", "").Replace(m.Content)
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	prompt := fmt.Sprintf("Discord user %s (unlinked) in server %s. Reply with %s using this target.\nchannel: %s\n\n%s", m.Author.ID, m.Guild, tool, target(m.Channel, m.ID), text)
	e.host.Reached(org, agent, m.Channel)
	if perr := e.host.Deliver(ctx, org, agent, extension.WithStyle(prompt, e.host.Style(org)), "Discord user "+m.Author.ID); perr != nil {
		e.host.Log().Warn("Discord delivery failed", "org", org, "code", perr.Code)
	}
}
