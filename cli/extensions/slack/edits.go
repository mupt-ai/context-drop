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
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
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
	// Held is until when a server is dealing with the message, or with an edit of it (see hold).
	Held time.Time `json:"held,omitzero"`
}

// handedOver is an org's messages last handed to agents, oldest first.
type handedOver struct {
	Messages []handed `json:"messages,omitempty"`
}

// at finds a message among them, or gives -1.
func (h handedOver) at(app string, ev event) int {
	return slices.IndexFunc(h.Messages, func(m handed) bool { return m.App == app && m.Channel == ev.Channel && m.TS == ev.TS })
}

// add puts a message among them, and gives where. The oldest make room for it, but for those being dealt with.
func (h *handedOver) add(m handed) int {
	h.Messages = append(h.Messages, m)
	for i := 0; len(h.Messages) > maxHanded && i < len(h.Messages)-1; {
		if time.Now().Before(h.Messages[i].Held) {
			i++
			continue
		}
		h.Messages = slices.Delete(h.Messages, i, i+1)
	}
	return len(h.Messages) - 1
}

// handedKey is where an org's handedOver is saved: apart from the extension's state, which is read many
// times for each event.
const handedKey = Name + ".handed"

// maxHanded is how many messages an org's handedOver keeps. An edit of an older one is not passed on.
const maxHanded = 500

// holdFor is the longest a message is held for: more than a copy of its agent may take to answer it, and its
// delivery after that. Only a server that stopped in the middle holds one so long.
const holdFor = pool.AskWait + 5*time.Minute

// editGrace is how long an edit of a message just said waits for the message to turn up: Slack sends each on
// its own, and the edit may be looked at first.
const editGrace = 3 * time.Second

var (
	errHeld     = errors.New("held")
	errNotNoted = errors.New("not noted")
)

// hold has a message and the edits of it dealt with one at a time, on whichever server: an edit made while
// a model still reads the message, or a copy of its agent is asked it, waits until the agents that get the
// message have it, and a later edit waits for an earlier one. It gives how to let the message go. For an
// edit, it is not ok when the message is with no agent and on its way to none.
func (e *Ext) hold(ctx context.Context, org, app string, ev event, isEdit bool) (release func(), ok bool) {
	ctx = context.WithoutCancel(ctx) // what is waited for may outlast the event that waits
	var until, grace time.Time
	if isEdit && !stale(ev.TS, time.Minute) {
		grace = time.Now().Add(editGrace)
	}
	take := func(h *handedOver) error {
		i := h.at(app, ev)
		switch {
		case i < 0 && time.Now().Before(grace):
			return errHeld
		case i < 0 && isEdit:
			return errNotNoted
		case i < 0:
			i = h.add(handed{App: app, Channel: ev.Channel, TS: ev.TS, Agents: map[string]string{}})
		case time.Now().Before(h.Messages[i].Held):
			return errHeld
		}
		until = time.Now().Add(holdFor).UTC().Round(0)
		h.Messages[i].Held = until
		return nil
	}
	for wait := 100 * time.Millisecond; ; wait = min(2*wait, 2*time.Second) {
		var h handedOver
		err := e.host.Update(ctx, handedKey, org, &h, func() error { return take(&h) })
		if errors.Is(err, errHeld) {
			time.Sleep(wait)
			continue
		}
		if errors.Is(err, errNotNoted) {
			return nil, false
		}
		if err != nil {
			e.log().Warn("slack message not held", "org", org, "err", err)
			return func() {}, true
		}
		break
	}
	return func() {
		var h handedOver
		err := e.host.Update(ctx, handedKey, org, &h, func() error {
			i := h.at(app, ev)
			if i < 0 || !h.Messages[i].Held.Equal(until) {
				return errNoChange
			}
			h.Messages[i].Held = time.Time{}
			if len(h.Messages[i].Agents) == 0 {
				h.Messages = slices.Delete(h.Messages, i, i+1) // it went to nobody
			}
			return nil
		})
		if err != nil && !errors.Is(err, errNoChange) {
			e.log().Warn("slack message not let go", "org", org, "err", err)
		}
	}, true
}

// wording is when what a message says was edited, or "" as it was first said. A later one sorts after.
func (ev event) wording() string {
	if ev.Edited == nil {
		return ""
	}
	return ev.Edited.TS
}

// handOver gives an agent a person's message, as DeliverWatched does, and notes that it did, for an edit
// of the message to follow it. The caller holds the message (see hold). app is the agent's own bot's, or
// empty for the org's app.
func (e *Ext) handOver(ctx context.Context, org, agent, app string, ev event, text, from string, w extensionapi.Watch, files ...pool.Attachment) *pool.Error {
	if perr := e.shost.DeliverWatched(ctx, org, agent, text, from, w, files...); perr != nil {
		return perr
	}
	e.noteHanded(ctx, org, agent, app, ev)
	return nil
}

// noteHanded notes that an agent has a message as ev words it.
func (e *Ext) noteHanded(ctx context.Context, org, agent, app string, ev event) {
	var h handedOver
	err := e.host.Update(context.WithoutCancel(ctx), handedKey, org, &h, func() error {
		i := h.at(app, ev)
		if i < 0 {
			return errNotNoted
		}
		h.Messages[i].Agents[agent] = max(h.Messages[i].Agents[agent], ev.wording())
		return nil
	})
	if err != nil {
		e.log().Warn("slack message handed over not noted", "org", org, "err", err)
	}
}

// handedTo are the agents that were given a message through app, each with the wording it has.
func (e *Ext) handedTo(org, app string, ev event) map[string]string {
	var h handedOver
	if _, err := e.host.Get(handedKey, org, &h); err != nil {
		e.log().Warn("slack messages handed over", "org", org, "err", err)
		return nil
	}
	if i := h.at(app, ev); i >= 0 {
		return h.Messages[i].Agents
	}
	return nil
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
	org := inst.Org
	release, ok := e.hold(ctx, org, "", ev, true)
	if !ok {
		e.count(org, viaApp, notEditFollowed)
		return
	}
	defer release()
	ctx, cancel := afresh(ctx)
	defer cancel()
	agents := e.handedTo(org, "", ev)
	maps.DeleteFunc(agents, func(_, has string) bool { return has >= ev.wording() })
	if len(agents) == 0 {
		return // they have a later wording
	}
	cl := Client{Token: tok, Base: e.API}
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
	// Each agent is reached on its own, as in deliver: one on a slow machine must not use up another's time.
	var wg sync.WaitGroup
	for id := range agents {
		wg.Go(func() { e.handEdit(ctx, org, id, "", member, opened, where, replyRef, note, ev) })
	}
	wg.Wait()
}

// afresh gives an edit time of its own, since it may have waited for its message.
func afresh(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
}

// deliverEditToBot hands a person's edit of a message, heard by an agent's own bot, to that agent, when the
// bot gave it the message. The caller holds the message.
func (e *Ext) deliverEditToBot(ctx context.Context, org string, b Bot, env envelope, ev event) {
	if b.TokenSealed == "" || b.Archived || b.Agent == "" {
		return
	}
	has, ok := e.handedTo(org, b.AppID, ev)[b.Agent]
	if !ok {
		e.count(org, viaBot, notEditFollowed)
		return
	}
	if has >= ev.wording() {
		return // it has a later wording
	}
	tok, err := e.unseal(b.TokenSealed)
	if err != nil {
		return
	}
	cl := Client{Token: tok, Base: e.API}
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
	e.handEdit(ctx, org, b.Agent, b.AppID, member, "", where, replyRef, note, ev)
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
	_, ok := e.handedTo(org, b.AppID, ev)[b.Agent]
	return !ok && ev.ChannelType != "im" && strings.Contains(ev.Text, mention) && !strings.Contains(ev.was, mention)
}

// handEdit gives an agent a message as its author edited it, from that person as the message was. where is
// the conversation, as the agent was told of it, replyRef what a reply there is sent to, and note says the
// message is addressed to someone else. app is what the message was handed over through, and opened the agent
// that last opened the DM. The edit lets the agent
// post nowhere the message did not, and one an agent does not get is told of by the next message said there.
func (e *Ext) handEdit(ctx context.Context, org, agent, app string, m Member, opened, where, replyRef, note string, ev event) {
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
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if perr := e.shost.Deliver(e.asPerson(ctx, org, ev), org, agent, text, m.Name+" on Slack"); perr != nil {
		e.log().Info("slack edit not delivered", "org", org, "agent", agent, "err", perr.Message)
		return
	}
	e.noteHanded(ctx, org, agent, app, ev)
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
