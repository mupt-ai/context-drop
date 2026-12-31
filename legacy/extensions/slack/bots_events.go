package slack

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// Every bot's events come to one route, keyed by its app ID.

func (e *Ext) handleBotEvents(w http.ResponseWriter, r *http.Request) {
	appID := r.PathValue("app")
	org, ok, err := e.host.Owner(appKey, appID)
	if err != nil || !ok {
		sdk.WriteError(w, http.StatusNotFound, "not_found", "no such bot")
		return
	}
	b, err := e.botNamed(org, appID)
	if err != nil {
		sdk.WriteError(w, http.StatusNotFound, "not_found", "no such bot")
		return
	}
	secret, err := e.host.Unseal(b.SigningSecretSealed)
	if err != nil {
		sdk.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	env, ok := e.verified(w, r, secret)
	if !ok {
		return
	}
	if env.APIAppID != "" && env.APIAppID != appID {
		return // signed by this app, but about another: ignore
	}
	bg := context.WithoutCancel(r.Context())
	go func() {
		ctx, cancel := context.WithTimeout(bg, 2*time.Minute)
		defer cancel()
		e.deliverToBot(ctx, org, appID, env)
	}()
}

func (e *Ext) deliverToBot(ctx context.Context, org, appID string, env envelope) {
	ev := env.Event
	b, err := e.botNamed(org, appID)
	if err != nil {
		return
	}
	if ev.Type == "app_uninstalled" {
		_ = e.withBot(org, appID, func(b *Bot) error { b.TokenSealed, b.BotUserID = "", ""; return nil })
		return
	}
	if ev.Type == "reaction_added" {
		e.reaction(ctx, org, appID, env)
		return
	}
	if (ev.Type != "message" && ev.Type != "app_mention") || ev.BotID != "" || ev.User == "" || ev.User == b.BotUserID {
		return
	}
	if b.TokenSealed == "" {
		e.count(org, viaBot, notBotInstalled)
		return
	}
	if ev.Subtype != "" && ev.Subtype != "file_share" && ev.Subtype != "thread_broadcast" {
		e.count(org, viaBot, notSubtype)
		return
	}
	dm := ev.ChannelType == "im"
	threaded := ev.ThreadTS != "" && ev.ThreadTS != ev.TS
	mention := "<@" + b.BotUserID + ">"
	mentioned := strings.Contains(ev.Text, mention)
	overheard := false
	if ev.Type == "message" && !dm {
		// A channel message reaches the bot as a reply in a thread it is in, or one its hire
		// overhears; a mention comes as app_mention.
		switch {
		case mentioned:
			return
		case !threaded:
			overheard = true
		case !e.botRouted(org, appID, ev.Channel, ev.ThreadTS):
			e.count(org, viaBot, notThreadFollowed)
			return
		}
	}
	if threaded {
		e.personSpoke(org, ev.Channel, ev.ThreadTS)
	}
	if !e.receives(org, b.Agent, "message") {
		// A person still spoke. Keep an authorized thread alive without
		// starting a new route, granting reply access or waking the hire.
		if threaded && !dm && !b.Archived && env.TeamID == b.TeamID {
			e.refreshMutedThread(org, b, ev)
		}
		return
	}
	tok, err := e.host.Unseal(b.TokenSealed)
	if err != nil {
		return
	}
	cl := Client{Token: tok, Base: e.API}
	if overheard {
		// The bot was invited to the channel, or Slack would not have told it: that is all its agent needs to
		// hear what is its business there, with no install of the org's app, auto mode, or channel given. Not
		// in a channel shared with another organization, nor from a workspace other than the bot's own.
		switch {
		case b.Archived:
			e.count(org, viaBot, notArchived)
		case b.Agent == "":
			e.count(org, viaBot, notNoAgent)
		case env.ExtShared:
			e.count(org, viaBot, notSlackConnect)
		case b.TeamID != "" && env.TeamID != b.TeamID:
			e.count(org, viaBot, notOtherWorkspace)
		default:
			e.overhear(ctx, org, env.TeamID, cl, ev, b)
		}
		return
	}
	root := ev.TS
	if threaded {
		root = ev.ThreadTS
	}
	notice := func(text string) {
		args := map[string]any{"channel": ev.Channel, "text": text}
		if !dm {
			args["thread_ts"] = root
		}
		_, _ = cl.Call(ctx, "chat.postMessage", args)
	}
	who := e.writer(org, ev.User)
	if who.Person == "" && e.restricted(org) {
		notice(notLinked)
		return
	}
	who.Name = e.userName(ctx, cl, org, ev.User)
	switch {
	case b.Archived:
		notice(b.Name + " is archived. `cdrop slack bots restart \"" + b.Name + "\"` brings it back.")
		return
	case b.Agent == "":
		notice(b.Name + " has no agent yet. `cdrop slack bots restart \"" + b.Name + "\" --agent <id>` gives it one.")
		return
	}
	// A DM at the top is answered at the top, as through the org's app; a reply in a thread stays in it,
	// and a channel message is answered in a thread under it.
	replyRef := ref(ev.Channel, root)
	if dm && !threaded {
		replyRef = ref(ev.Channel, "")
	}
	where := "a DM with " + b.Name
	switch {
	case dm:
	case mentioned:
		where = "<#" + ev.Channel + ">, mentioning " + b.Name
	default:
		where = "a thread you are in, in <#" + ev.Channel + ">"
	}
	shown := ev
	shown.Text = strings.TrimSpace(strings.ReplaceAll(ev.Text, mention, "@"+b.Name))
	// Every agent in a thread hears every reply there; one addressed to someone else says so. A DM is
	// said to the agent, whoever it names.
	note := ""
	if !dm {
		note = e.elsewhere(ctx, cl, org, ev.Text, b.BotUserID)
	}
	var msg string
	var files []agentapi.Attachment
	if e.host.AsApp(org, b.Agent) {
		// A hire answers with its own tools, not a command: it is given what they take, as
		// through the org's app, so a DM at the top comes with no thread to answer in. One said to it is
		// given its images, as the bot, from the bot's own workspace.
		if team := cmp.Or(b.TeamID, env.TeamID); dm || mentioned {
			files = give(&shown, team, appID, env.ExtShared || env.TeamID != team)
		}
		msg = hireText(who, note, appID, shown)
	} else {
		text := content(shown)
		if note != "" {
			text += "\n\n" + note
		}
		msg = fmt.Sprintf("Slack message from %s, in %s:\n\n%s\n\n%s",
			who.known(), where, text, replyLine(replyRef, dm && !threaded, ev))
	}
	if !dm {
		if err := e.botRoute(org, appID, ev.Channel, root, b.Agent); err != nil {
			e.host.Log().Warn("slack bot route", "err", err)
		}
	}
	// 📨 says it was handed over; 👀 takes its place when the agent takes it in (see Receipts), which for
	// an agent in the middle of something is when it gets to it. A hire reacts only by choice (see reactSlack).
	hire := hireAgent(b.Agent)
	if !hire {
		_, _ = cl.Call(ctx, "reactions.add", map[string]any{"channel": ev.Channel, "timestamp": ev.TS, "name": reactDelivered})
	}
	thread := root
	if dm {
		thread = "" // a notice in a DM is not threaded, as above
	}
	watch := sdk.Watch{Message: watched(ev.Channel, ev.TS, appID), Conversation: watched(ev.Channel, thread, appID)}
	// A hire may answer where it was asked. That is so before the message is handed over: it can
	// be answering before the hand-over returns, and its answer must not be refused. A reply in a thread it
	// is in only because it overheard the top asks it nothing: it may answer in that thread, as it could
	// already, and is not given the channel.
	if dm || mentioned || !e.overheardThread(org, appID, ev.Channel, root, b.Agent) {
		e.host.Reached(org, b.Agent, ev.Channel)
	}
	typingID := e.beginTyping(org, appID, ev.Channel, root, ev.TS, dm && !threaded, []string{b.Agent})
	if perr := e.host.DeliverWatched(e.asWriter(ctx, org, appID, appID, b.Agent, who, env.TeamID, ev), org, b.Agent, msg, who.Name+" on Slack", watch, files...); perr != nil {
		e.cancelTyping(org, typingID)
		if !hire {
			_, _ = cl.Call(ctx, "reactions.remove", map[string]any{"channel": ev.Channel, "timestamp": ev.TS, "name": reactDelivered})
		}
		if perr.Code == "not_found" {
			notice(fmt.Sprintf("%s's agent (`%s`) has ended. `cdrop slack bots restart \"%s\" --agent <id>` points it at a new one.", b.Name, b.Agent, b.Name))
			return
		}
		notice("Not delivered to `" + b.Agent + "` (" + perr.Message + ").")
		return
	}
	e.startTyping(ctx, org, appID, cl, ev.Channel, root, typingID, "is typing…", []string{b.Agent})
}

func (e *Ext) refreshMutedThread(org string, b Bot, ev event) {
	linked := e.writer(org, ev.User).Person != ""
	err := e.update(org, func(st *state) error {
		if !linked && st.restricted() {
			return errNoChange
		}
		for i, r := range st.Routes {
			if r.App == b.AppID && r.Channel == ev.Channel && r.TS == ev.ThreadTS && time.Since(r.At) < routeTTL && slices.Contains(r.Agents, b.Agent) {
				st.Routes[i].At = time.Now().UTC()
				return nil
			}
		}
		return errNoChange
	})
	if err != nil && err != errNoChange {
		e.host.Log().Warn("refresh muted Slack thread", "err", err)
	}
}
