package slack

// A person who edits a message an agent was already given, to fix a typo or say what they meant, has the
// agent told: it gets the message as it now reads, said to be an edit of the one it has. An edit goes to
// the agents its message was handed to and to no others, so each hand-over is noted (see handOver): who is
// in a thread or a DM now need not have been when the message was said. An edit anywhere else in a channel
// wakes nobody, as the message did not.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// ── which agents were handed a message ─────────────────────────────────────

// handed is a person's message agents were given, and through what: the agent's own bot's app, or the org's
// app when App is empty.
type handed struct {
	App     string `json:"app,omitempty"`
	Channel string `json:"channel"`
	TS      string `json:"ts"`
	// Agents are who was given it, each with the wording it has: when that was edited, or "" as first said.
	Agents map[string]string `json:"agents"`
}

// handedOver is an org's messages last handed to agents, oldest first.
type handedOver struct {
	Messages []handed `json:"messages,omitempty"`
}

// at finds a message among them, or gives -1.
func (h handedOver) at(app string, ev event) int {
	return slices.IndexFunc(h.Messages, func(m handed) bool { return m.App == app && m.Channel == ev.Channel && m.TS == ev.TS })
}

// handedKey is where an org's handedOver is saved: apart from the extension's state, which is read many
// times for each event.
const handedKey = Name + ".handed"

// maxHanded is how many messages an org's handedOver keeps. An edit of an older one is not passed on.
const maxHanded = 500

// wording is when what a message says was edited, or "" as it was first said. A later one sorts after.
func (ev event) wording() string {
	if ev.Edited == nil {
		return ""
	}
	return ev.Edited.TS
}

// handOver gives an agent a person's message, as DeliverWatched does, and notes that it did, for an edit
// of the message to follow it. app is the agent's own bot's, or empty for the org's app.
func (e *Ext) handOver(ctx context.Context, org, agent, app string, ev event, text, from string, w extensionapi.Watch, files ...pool.Attachment) *pool.Error {
	if perr := e.shost.DeliverWatched(ctx, org, agent, text, from, w, files...); perr != nil {
		return perr
	}
	var h handedOver
	err := e.host.Update(context.WithoutCancel(ctx), handedKey, org, &h, func() error {
		i := h.at(app, ev)
		if i < 0 {
			h.Messages = append(h.Messages, handed{App: app, Channel: ev.Channel, TS: ev.TS, Agents: map[string]string{}})
			h.Messages = h.Messages[max(0, len(h.Messages)-maxHanded):]
			i = len(h.Messages) - 1
		}
		h.Messages[i].Agents[agent] = max(h.Messages[i].Agents[agent], ev.wording())
		return nil
	})
	if err != nil {
		e.log().Warn("slack message handed over not noted", "org", org, "err", err)
	}
	return nil
}

// wasHanded says an agent was given a message through app.
func (e *Ext) wasHanded(org, app string, ev event, agent string) bool {
	var h handedOver
	if _, err := e.host.Get(handedKey, org, &h); err != nil {
		return false
	}
	i := h.at(app, ev)
	if i < 0 {
		return false
	}
	_, ok := h.Messages[i].Agents[agent]
	return ok
}

// outdated are the agents that were given a message through app and have an older wording of it than ev,
// each of them once: they are noted as having this one.
func (e *Ext) outdated(ctx context.Context, org, app string, ev event) []string {
	var h handedOver
	var out []string
	err := e.host.Update(ctx, handedKey, org, &h, func() error {
		out = nil
		if i := h.at(app, ev); i >= 0 {
			for agent, has := range h.Messages[i].Agents {
				if has < ev.wording() {
					out = append(out, agent)
					h.Messages[i].Agents[agent] = ev.wording()
				}
			}
		}
		if len(out) == 0 {
			return errNoChange
		}
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) {
		e.log().Warn("slack messages handed over", "org", org, "err", err)
		return nil
	}
	slices.Sort(out)
	return out
}

// arriving is how long after it was said a message may still be on its way to an agent: a model reads some
// first, and one a copy of the agent was asked is the agent's own when the copy can't answer.
const arriving = pool.AskWait + time.Minute

// follow passes an edit on, with hand, to the agents given its message through app. An edit made while the
// message may be on its way still waits for it, so no agent is left with the old wording.
func (e *Ext) follow(ctx context.Context, org, app, via string, ev event, hand func(agents []string)) {
	told := false
	for wait := 250 * time.Millisecond; ; wait = min(2*wait, 15*time.Second) {
		if agents := e.outdated(ctx, org, app, ev); len(agents) > 0 {
			told = true
			hand(agents)
		}
		if stale(ev.TS, arriving) {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
	if !told {
		e.count(org, via, notEditFollowed)
	}
}

// ── edits ──────────────────────────────────────────────────────────────────

// changed is the subtype of the message event Slack sends when a message changes: Message is the message
// as it is now, and PreviousMessage as it was.
const changed = "message_changed"

// edit is who last edited a message, and when.
type edit struct {
	User string `json:"user"`
	TS   string `json:"ts"`
}

// maxWas is how much of what a message said before its edit an agent is shown.
const maxWas = 1000

// revised is the message a message_changed event is about, as the event of a person saying it would be,
// when its author edited what it says. Slack sends the same event when it unfurls a link, when an app
// updates its own message, and when anything else about a message changes: none of those is an edit a
// person made to the text, and they are not ok.
func (ev event) revised() (event, bool) {
	now, was := ev.Message, ev.PreviousMessage
	if ev.Type != "message" || ev.Subtype != changed || now == nil || was == nil || now.Text == was.Text {
		return event{}, false
	}
	if now.BotID != "" || now.User == "" || now.Edited == nil || now.Edited.User != now.User {
		return event{}, false
	}
	if now.Subtype != "" && now.Subtype != "file_share" && now.Subtype != "thread_broadcast" {
		return event{}, false
	}
	out := *now
	out.Type, out.Channel, out.ChannelType = "message", ev.Channel, ev.ChannelType
	out.Message, out.PreviousMessage = nil, nil
	out.was = was.Text
	return out, true
}

// editor is the person who edited a message, when what they say may reach the org's agents: someone linked
// to the org, or, in an org open to its workspace, anyone of that workspace. outside says the conversation
// is shared with another organization, or is not in the workspace the app is installed in: there only a
// linked person's edit counts. Nobody is told their edit went nowhere.
func (e *Ext) editor(ctx context.Context, cl Client, org, team string, ev event, restricted, outside bool) (Member, bool) {
	if m, ok := e.Member(org, ev.User); ok {
		return m, true
	}
	if restricted || outside || (ev.UserTeam != "" && ev.UserTeam != team) {
		return Member{}, false
	}
	return Member{Org: org, UserID: ev.User, Name: e.userName(ctx, cl, org, ev.User)}, true
}

// deliverEdit hands a person's edit of a message, heard by the org's app, to the agents the app gave the
// message to.
func (e *Ext) deliverEdit(ctx context.Context, from, team string, shared bool, told event) {
	ev, ok := told.revised()
	if !ok {
		return
	}
	inst, tok, err := e.byTeam(team)
	if err != nil || ev.User == inst.BotUserID || (from != "" && inst.Org != from) || (from == "" && inst.AppID != "") {
		return // as deliver: not this app's to speak for
	}
	cl := Client{Token: tok, Base: e.API}
	e.follow(ctx, inst.Org, "", viaApp, ev, func(agents []string) { e.handEdits(ctx, cl, inst, team, shared, ev, agents) })
}

// handEdits hands an edit the org's app heard to agents given the message.
func (e *Ext) handEdits(ctx context.Context, cl Client, inst Workspace, team string, shared bool, ev event, agents []string) {
	org := inst.Org
	member, ok := e.editor(ctx, cl, org, team, ev, inst.Restricted, shared)
	if !ok {
		return
	}
	threaded := ev.ThreadTS != "" && ev.ThreadTS != ev.TS
	replyRef := ref(ev.Channel, "")
	if threaded {
		e.personSpoke(org, ev.Channel, ev.ThreadTS)
		replyRef = ref(ev.Channel, ev.ThreadTS)
	}
	where, note, opened := "a DM", "", ""
	if ev.ChannelType != "im" {
		where = "a thread in <#" + ev.Channel + ">"
		note = e.elsewhere(ctx, cl, org, ev.Text, inst.BotUserID)
	} else if last := e.routed(org, ev.Channel, ""); len(last) > 0 && (!threaded || len(e.routed(org, ev.Channel, ev.ThreadTS)) == 0) {
		// As in deliver: a front agent is told which agent may be waiting on an answer in the DM it has.
		opened = last[0]
	}
	for _, id := range agents {
		e.handEdit(ctx, org, id, member, opened, where, replyRef, note, ev)
	}
}

// deliverEditToBot hands a person's edit of a message, heard by an agent's own bot, to that agent, when the
// bot gave it the message.
func (e *Ext) deliverEditToBot(ctx context.Context, org string, b Bot, env envelope, ev event) {
	if b.TokenSealed == "" || b.Archived || b.Agent == "" {
		return
	}
	tok, err := e.unseal(b.TokenSealed)
	if err != nil {
		return
	}
	cl := Client{Token: tok, Base: e.API}
	e.follow(ctx, org, b.AppID, viaBot, ev, func(agents []string) {
		if slices.Contains(agents, b.Agent) {
			e.handEditFromBot(ctx, cl, org, b, env, ev)
		}
	})
}

// handEditFromBot hands an edit a bot heard to its agent, which was given the message.
func (e *Ext) handEditFromBot(ctx context.Context, cl Client, org string, b Bot, env envelope, ev event) {
	team := cmp.Or(b.TeamID, env.TeamID)
	member, ok := e.editor(ctx, cl, org, team, ev, e.restricted(org), env.ExtShared || env.TeamID != team)
	if !ok {
		return
	}
	dm := ev.ChannelType == "im"
	threaded := ev.ThreadTS != "" && ev.ThreadTS != ev.TS
	if threaded {
		e.personSpoke(org, ev.Channel, ev.ThreadTS)
	}
	replyRef := ref(ev.Channel, cmp.Or(ev.ThreadTS, ev.TS))
	if dm && !threaded {
		replyRef = ref(ev.Channel, "")
	}
	where, note := "a DM with "+b.Name, ""
	if !dm {
		where = "a thread you are in, in <#" + ev.Channel + ">"
		if !threaded {
			where = "<#" + ev.Channel + ">"
		}
		note = e.elsewhere(ctx, cl, org, ev.Text, b.BotUserID)
	}
	mention := "<@" + b.BotUserID + ">"
	ev.Text = strings.TrimSpace(strings.ReplaceAll(ev.Text, mention, "@"+b.Name))
	ev.was = strings.TrimSpace(strings.ReplaceAll(ev.was, mention, "@"+b.Name))
	e.handEdit(ctx, org, b.Agent, member, "", where, replyRef, note, ev)
}

// editedMention says an app_mention is of a message a person edited. Where the bot is told of messages
// changing (see toldOfEdits), Slack tells of the edit as a message that changed too, which says what the
// message said before, and that event alone is acted on (see mentionedByEdit and deliverEditToBot): acting
// on both would hand the agent one edit twice.
func editedMention(ev event) bool { return ev.Type == "app_mention" && ev.Edited != nil }

// toldOfEdits says a bot hears of a message changing in a conversation: it does in a channel, public or
// private, whose message events it gets. In a group DM it is told of mentions and nothing else, so an
// edited mention there is all it hears of the edit; a conversation Slack won't describe is taken for one.
func toldOfEdits(ctx context.Context, cl Client, channel string) bool {
	raw, err := cl.Get(ctx, "conversations.info", url.Values{"channel": {channel}})
	if err != nil {
		return false
	}
	var out struct {
		Channel struct {
			ID     string `json:"id"`
			IsMpim bool   `json:"is_mpim"`
			IsIM   bool   `json:"is_im"`
		} `json:"channel"`
	}
	return json.Unmarshal(raw, &out) == nil && out.Channel.ID != "" && !out.Channel.IsMpim && !out.Channel.IsIM
}

// mentionedByEdit says an edit put a mention of the bot into a message in a channel that the bot never gave
// its agent. That is a mention, not a correction to anything the agent has, and is taken to it as one.
func (e *Ext) mentionedByEdit(org string, b Bot, ev event) bool {
	mention := "<@" + b.BotUserID + ">"
	return ev.ChannelType != "im" && strings.Contains(ev.Text, mention) && !strings.Contains(ev.was, mention) &&
		!e.wasHanded(org, b.AppID, ev, b.Agent)
}

// handEdit gives an agent a message as its author edited it, from that person as the message was. where is
// the conversation, as the agent was told of it, replyRef what a reply there is sent to, and note says the
// message is addressed to someone else. opened is the agent that last opened the DM. The edit lets the agent
// post nowhere the message did not, and one an agent does not get is told of by the next message said there.
func (e *Ext) handEdit(ctx context.Context, org, agent string, m Member, opened, where, replyRef, note string, ev event) {
	// An edit changes what a message says, not the files it came with, which the agent was told of or given
	// with the message: they are not told of again as files it can't open.
	attached := len(ev.Files) > 0 || ev.Subtype == "file_share"
	ev.Files, ev.Subtype = nil, ""
	var text string
	if e.shost.AsApp(ctx, org, agent) {
		// A hire answers with its own tools, and is given what they take (see frontText).
		lines := editNote(ev, attached)
		if note != "" {
			lines = note + "\n" + lines
		}
		if opened == agent {
			opened = ""
		}
		text = frontText(m, opened, lines, ev)
	} else {
		said := content(ev)
		if note != "" {
			said += "\n\n" + note
		}
		top := ev.ChannelType == "im" && (ev.ThreadTS == "" || ev.ThreadTS == ev.TS)
		text = fmt.Sprintf("Slack message from %s (a person on the org's Slack) in %s, edited. %s\n\n%s\n\n%s",
			m.Name, where, editNote(ev, attached), said, replyLine(replyRef, top, ev))
		text = pool.WithStyle(text, e.shost.Style(ctx, org))
	}
	// A fresh deadline: the edit may have waited for its message.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if perr := e.shost.Deliver(e.asPerson(ctx, org, ev), org, agent, text, m.Name+" on Slack"); perr != nil {
		e.log().Info("slack edit not delivered", "org", org, "agent", agent, "err", perr.Message)
	}
}

// editNote tells an agent that the message it is being given is one it was given before, since edited by
// whoever said it, and what it said then. What it says now follows the note.
func editNote(ev event, attached bool) string {
	note := fmt.Sprintf("They edited a message you were already given (ts %s): take this as a correction to that message, not a new one.", ev.TS)
	if attached {
		note += " The files it came with are as they were."
	}
	was := strings.TrimSpace(ev.was)
	if was == "" {
		return note + " It had no text before. It now says:"
	}
	if utf8.RuneCountInString(was) > maxWas {
		was = string([]rune(was)[:maxWas]) + "…"
	}
	return note + " Before the edit it said:\n> " + strings.ReplaceAll(was, "\n", "\n> ") + "\nIt now says:"
}
