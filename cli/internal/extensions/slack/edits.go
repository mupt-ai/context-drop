package slack

// A person who edits a message an agent was already given, to fix a typo or say what they meant, has the
// agent told: it gets the message as it now reads, said to be an edit of the one it has. Only where the
// message itself reached an agent: a DM, a thread an agent is in, a message that mentioned the app or that
// a bot's agent overheard. An edit anywhere else in a channel wakes nobody, as the message did not.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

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
	// An edit changes what a message says, not the files it came with, which its agent was told of or given
	// with the message: they are not told of again as files it can't open.
	out.attached = len(now.Files) > 0 || now.Subtype == "file_share"
	out.Files, out.Subtype = nil, ""
	return out, true
}

// editsTTL is how long an edit that was handed over is remembered: longer than Slack takes to tell of it
// again.
const editsTTL = 24 * time.Hour

// Handed is an edit of a message that an app ("" for the org's app) took to its agents.
type Handed struct {
	App     string    `json:"app,omitempty"`
	Channel string    `json:"channel"`
	TS      string    `json:"ts"`
	Edited  string    `json:"edited"`
	At      time.Time `json:"at"`
}

func (h Handed) is(app string, ev event) bool {
	return h.App == app && h.Channel == ev.Channel && h.TS == ev.TS && h.Edited == ev.Edited.TS
}

// takeEdit reports whether one edit of a message is this caller's to hand over through an app: it is the
// first to take it. Slack names an edit by the message and when it was edited, whatever event tells of it,
// and may tell of one twice, so an edit is handed over once. Whoever takes one and then hands it to no
// agent gives it back with dropEdit, so the next telling of it is not lost.
func (e *Ext) takeEdit(org, app string, ev event) bool {
	err := e.update(org, func(st *state) error {
		now := time.Now().UTC()
		st.Edits = slices.DeleteFunc(st.Edits, func(h Handed) bool { return now.Sub(h.At) > editsTTL })
		if slices.ContainsFunc(st.Edits, func(h Handed) bool { return h.is(app, ev) }) {
			return errNoChange
		}
		st.Edits = append(st.Edits, Handed{App: app, Channel: ev.Channel, TS: ev.TS, Edited: ev.Edited.TS, At: now})
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) {
		e.host.Log().Warn("slack edit", "err", err)
	}
	return err == nil
}

// dropEdit gives back an edit that was taken and reached no agent.
func (e *Ext) dropEdit(org, app string, ev event) {
	if err := e.update(org, func(st *state) error {
		st.Edits = slices.DeleteFunc(st.Edits, func(h Handed) bool { return h.is(app, ev) })
		return nil
	}); err != nil {
		e.host.Log().Warn("slack edit", "err", err)
	}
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

// deliverEdit hands a person's edit of a message, heard by the org's app, to the agents the message went
// to: those in its thread, the agent its DM is with, or the org's front agent for one said to the app.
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
	cl := Client{Token: tok, Base: e.API}
	threaded := ev.ThreadTS != "" && ev.ThreadTS != ev.TS
	dm := ev.ChannelType == "im"
	// The message reached the front agent as one said to the app if it mentioned the app before the edit.
	mentioned := inst.BotUserID != "" && strings.Contains(ev.was, "<@"+inst.BotUserID+">")
	linked, _ := e.Member(org, ev.User)
	front, hasFront := e.host.Front(org, extensions.Sender{Machine: linked.AddedBy, Channel: ev.Channel})
	var agents []string
	replyRef := ref(ev.Channel, "")
	if threaded {
		agents = e.routed(org, ev.Channel, ev.ThreadTS)
		replyRef = ref(ev.Channel, ev.ThreadTS)
	}
	// As in deliver: with a front agent the DM is the front's, and it is told which agent may be waiting.
	opened := ""
	if len(agents) == 0 && dm {
		if last := e.routed(org, ev.Channel, ""); !hasFront {
			agents = last
		} else if len(last) > 0 && last[0] != front {
			opened = last[0]
		}
	}
	if len(agents) == 0 && hasFront && (dm || mentioned) {
		agents = []string{front}
	}
	if len(agents) == 0 {
		e.count(org, viaApp, notEditFollowed)
		return
	}
	member, ok := e.editor(ctx, cl, org, team, ev, inst.Restricted, shared)
	if !ok || !e.takeEdit(org, "", ev) {
		return
	}
	if threaded {
		e.personSpoke(org, ev.Channel, ev.ThreadTS)
	}
	where, note := "a DM", ""
	if !dm {
		where = "a thread in <#" + ev.Channel + ">"
		note = e.elsewhere(ctx, cl, org, ev.Text, inst.BotUserID)
	}
	handed := false
	for _, id := range agents {
		e.host.Reached(org, id, ev.Channel)
		// An agent that has ended is told of by the next message said here, not by an edit.
		if perr := e.handEdit(ctx, org, id, member, opened, where, replyRef, note, ev); perr != nil {
			e.host.Log().Info("slack edit not delivered", "org", org, "agent", id, "err", perr.Message)
			continue
		}
		handed = true
	}
	if !handed {
		e.dropEdit(org, "", ev)
	}
}

// deliverEditToBot hands a person's edit of a message, heard by an agent's own bot, to that agent, when the
// bot took the message to it: a DM with the bot, or anything in a thread the bot is in, which is where a
// mention of it and a message its agent overheard put it.
func (e *Ext) deliverEditToBot(ctx context.Context, org string, b Bot, env envelope) {
	ev, ok := env.Event.revised()
	if !ok || ev.User == b.BotUserID || b.TokenSealed == "" || b.Archived || b.Agent == "" {
		return
	}
	dm := ev.ChannelType == "im"
	threaded := ev.ThreadTS != "" && ev.ThreadTS != ev.TS
	root := cmp.Or(ev.ThreadTS, ev.TS)
	if !dm && !e.botRouted(org, b.AppID, ev.Channel, root) {
		e.count(org, viaBot, notEditFollowed)
		return
	}
	tok, err := e.host.Unseal(b.TokenSealed)
	if err != nil {
		return
	}
	cl := Client{Token: tok, Base: e.API}
	team := cmp.Or(b.TeamID, env.TeamID)
	member, ok := e.editor(ctx, cl, org, team, ev, e.restricted(org), env.ExtShared || env.TeamID != team)
	if !ok || !e.takeEdit(org, b.AppID, ev) {
		return
	}
	if threaded {
		e.personSpoke(org, ev.Channel, ev.ThreadTS)
	}
	replyRef := ref(ev.Channel, root)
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
	// As for the message itself: a thread the agent is in only because it overheard the top does not give it
	// the channel.
	if dm || !e.overheardThread(org, b.AppID, ev.Channel, root, b.Agent) {
		e.host.Reached(org, b.Agent, ev.Channel)
	}
	if perr := e.handEdit(ctx, org, b.Agent, member, "", where, replyRef, note, ev); perr != nil {
		e.host.Log().Info("slack edit not delivered", "org", org, "agent", b.Agent, "err", perr.Message)
		e.dropEdit(org, b.AppID, ev)
	}
}

// editedMention says an app_mention is of a message a person edited.
func editedMention(ev event) bool { return ev.Type == "app_mention" && ev.Edited != nil }

// followedMention says an edited mention is in a conversation the bot already takes to its agent. Slack
// tells of such an edit as a message that changed too, which says what the message said before and is what
// the agent is told of (see deliverEditToBot); telling it of the mention again would hand it the edit twice,
// once as if it were new. A mention edited into a message the bot never took to its agent is still a
// mention: it is taken as an edit is (see takeEdit) when it is handed over, since it puts the bot in the
// thread, where the event that says the message changed would then find the edit followed.
func (e *Ext) followedMention(org string, b Bot, ev event) bool {
	return editedMention(ev) && (ev.ChannelType == "im" || e.botRouted(org, b.AppID, ev.Channel, cmp.Or(ev.ThreadTS, ev.TS)))
}

// handEdit gives an agent a message as its author edited it. where is the conversation, as the agent was
// told of it, replyRef what a reply there is sent to, and note says the message is addressed to someone
// else. opened is the agent that last opened the DM, for the front agent that has the DM now.
func (e *Ext) handEdit(ctx context.Context, org, agent string, m Member, opened, where, replyRef, note string, ev event) *pool.Error {
	var text string
	if e.host.AsApp(org, agent) {
		// A persistent agent answers with its own tools, and is given what they take (see frontText).
		lines := editNote(ev)
		if note != "" {
			lines = note + "\n" + lines
		}
		text = frontText(m, opened, lines, ev)
	} else {
		said := content(ev)
		if note != "" {
			said += "\n\n" + note
		}
		dm := ev.ChannelType == "im"
		threaded := ev.ThreadTS != "" && ev.ThreadTS != ev.TS
		text = fmt.Sprintf("Slack message from %s (a person on the org's Slack) in %s, edited. %s\n\n%s\n\n%s",
			m.Name, where, editNote(ev), said, replyLine(replyRef, dm && !threaded, ev))
		text = pool.WithStyle(text, e.host.Style(org))
	}
	return e.host.Deliver(ctx, org, agent, text, m.Name+" on Slack")
}

// editNote tells an agent that the message it is being given is one it was given before, since edited by
// whoever said it, and what it said then. What it says now follows the note.
func editNote(ev event) string {
	note := fmt.Sprintf("They edited a message you were already given (ts %s): take this as a correction to that message, not a new one.", ev.TS)
	if ev.attached {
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
