package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

type event struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	User        string `json:"user"`
	BotID       string `json:"bot_id"`
	Text        string `json:"text"`
	Channel     string `json:"channel"`
	ChannelType string `json:"channel_type"`
	TS          string `json:"ts"`
	ThreadTS    string `json:"thread_ts"`
	// Files are the files the message came with (see content).
	Files []file `json:"files"`
	// UserTeam is the workspace of the person who said it, when Slack says.
	UserTeam string `json:"user_team"`
	// given are the files its agent is given with it (see give).
	given []string
}

// handleOrgEvents takes events from one org's own apps: the newest, which Slack checks the URL of before
// it is installed, and the one installed in the workspace.
func (e *Ext) handleOrgEvents(w http.ResponseWriter, r *http.Request) {
	org := r.PathValue("org")
	st, err := e.get(org)
	if err != nil {
		sdk.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	var sealed []string
	if st.App != nil {
		sealed = append(sealed, st.App.SigningSecretSealed)
	}
	if len(st.Installs) > 0 && st.Installs[0].SigningSealed != "" {
		sealed = append(sealed, st.Installs[0].SigningSealed)
	}
	if len(sealed) == 0 {
		sdk.WriteError(w, http.StatusNotFound, "not_found", "no Slack app for this org")
		return
	}
	var secrets []string
	for _, s := range sealed {
		secret, err := e.host.Unseal(s)
		if err != nil {
			sdk.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return
		}
		secrets = append(secrets, secret)
	}
	e.events(w, r, org, secrets...)
}

// envelope is a request from Slack's Events API.
type envelope struct {
	Type      string `json:"type"`
	Challenge string `json:"challenge"`
	TeamID    string `json:"team_id"`
	APIAppID  string `json:"api_app_id"`
	EventID   string `json:"event_id"`
	// ExtShared is set for an event in a channel shared with another organization (Slack Connect).
	ExtShared bool  `json:"is_ext_shared_channel"`
	Event     event `json:"event"`
}

// verified checks a request from Slack's Events API against an app's signing secrets and answers it.
// It returns the event when there is one to deliver, the first time any server sees it; Slack wants an
// answer within three seconds, so the caller delivers in the background.
func (e *Ext) verified(w http.ResponseWriter, r *http.Request, secrets ...string) (envelope, bool) {
	var env envelope
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		sdk.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return env, false
	}
	err = errors.New("no signing secret is configured")
	for _, secret := range secrets {
		if err = Verify(secret, r.Header, body, time.Now()); err == nil {
			break
		}
	}
	if err != nil {
		sdk.WriteError(w, http.StatusUnauthorized, "unauthorized", err.Error())
		return env, false
	}
	if err := json.Unmarshal(body, &env); err != nil {
		sdk.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return env, false
	}
	if env.Type == "url_verification" {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, env.Challenge)
		return env, false
	}
	w.WriteHeader(http.StatusOK)
	return env, env.Type == "event_callback" && !e.seenEvent(env.EventID)
}

// events handles a request from Slack's Events API to an org's own app, signed with one of its secrets.
func (e *Ext) events(w http.ResponseWriter, r *http.Request, org string, secrets ...string) {
	env, ok := e.verified(w, r, secrets...)
	if !ok {
		return
	}
	bg := context.WithoutCancel(r.Context())
	go func() {
		// An ask can take as long as a copy of the agent takes to answer.
		ctx, cancel := context.WithTimeout(bg, pool.AskWait+time.Minute)
		defer cancel()
		e.deliver(ctx, org, env.TeamID, env.ExtShared, env.Event)
	}()
}

// deliver pushes a person's message to the agents waiting on it: a reply in a thread an agent posted
// in goes to every agent in that thread, and a DM goes to the agent that last opened the DM. Anything
// else in a channel stays there, for agents to pull with a read, unless a hire overhears it
// (see hear.go).
//
// An org with a front agent (a hire) has someone to take what people say to the app itself:
// a DM outside any agent's thread, and a message that mentions the app where no agent is waiting.
func (e *Ext) deliver(ctx context.Context, org, team string, shared bool, ev event) {
	if ev.Type != "message" || ev.BotID != "" || ev.User == "" {
		return
	}
	if ev.Subtype != "" && ev.Subtype != "file_share" && ev.Subtype != "thread_broadcast" {
		return
	}
	inst, tok, err := e.workspace(org)
	if err != nil || inst.TeamID != team || ev.User == inst.BotUserID {
		return
	}
	cl := Client{Token: tok, Base: e.API}
	threaded := ev.ThreadTS != "" && ev.ThreadTS != ev.TS
	dm := ev.ChannelType == "im"
	mentioned := inst.BotUserID != "" && strings.Contains(ev.Text, "<@"+inst.BotUserID+">")
	who := e.writer(org, ev.User)
	front, hasFront := e.host.Front(org, sdk.Sender{Person: who.Person, Channel: ev.Channel})
	var agents []string
	replyRef := ref(ev.Channel, "")
	if threaded {
		e.personSpoke(org, ev.Channel, ev.ThreadTS)
		agents = e.routed(org, ev.Channel, ev.ThreadTS)
		replyRef = ref(ev.Channel, ev.ThreadTS)
	}
	// opened is the agent that last opened this DM. With a front agent the DM is the front's, and it is
	// told which agent may be waiting on the answer.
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
	if len(agents) == 0 && !dm && !mentioned {
		// A channel message no agent is waiting on, and not said to the app: pull only, unless a hire
		// given the channel overhears it, which through the org's app is in auto mode.
		if !threaded && modeOf(inst) == ModeAuto {
			e.overhear(ctx, org, team, cl, ev, nil)
		}
		return
	}
	notice := func(text string) {
		args := map[string]any{"channel": ev.Channel, "text": text}
		if threaded {
			args["thread_ts"] = ev.ThreadTS
		}
		_, _ = cl.Call(ctx, "chat.postMessage", args)
	}
	if who.Person == "" && inst.Restricted {
		if dm {
			notice(notLinked)
		}
		return
	}
	who.Name = e.userName(ctx, cl, org, ev.User)
	if len(agents) == 0 {
		notice("No agent is waiting on you here. Agents reach you first; reply in the thread or DM they open.")
		return
	}
	where := "a DM"
	if !dm {
		where = "a thread in <#" + ev.Channel + ">"
	}
	// Every agent in a thread hears every reply there; one addressed to someone else says so. A DM is
	// said to the agent, whoever it names.
	note := ""
	if !dm {
		note = e.elsewhere(ctx, cl, org, ev.Text, inst.BotUserID)
	}
	said := content(ev)
	if note != "" {
		said += "\n\n" + note
	}
	text := fmt.Sprintf("Slack message from %s, in %s:\n\n%s\n\n%s",
		who.known(), where, said, replyLine(replyRef, dm && !threaded, ev))
	style := e.host.Style(org)
	text = pool.WithStyle(text, style)
	// 📨 says it was handed over at once; 👀 joins it when an agent takes it in (see Receipts), which
	// may be after the agent's current tool call or turn. A message a copy answers gets neither: the
	// answer says it. Nor does one for a hire, which reacts only by choice (see reactSlack).
	react := func(ctx context.Context, method, name string) {
		_, _ = cl.Call(ctx, "reactions."+method, map[string]any{"channel": ev.Channel, "timestamp": ev.TS, "name": name})
	}
	var handed atomic.Bool
	var once sync.Once
	handOff := func(ctx context.Context) {
		once.Do(func() {
			handed.Store(true)
			react(ctx, "add", reactDelivered)
		})
	}
	watch := sdk.Watch{Message: watched(ev.Channel, ev.TS, ""), Conversation: watched(ev.Channel, ev.ThreadTS, "")}
	// A question for someone else is not one for the agents' copies to answer.
	ask := note == "" && slices.ContainsFunc(agents, func(id string) bool { return !hireAgent(id) }) && e.asks(ctx, org, inst, ev.Text)
	question := fmt.Sprintf("A question from %s, in %s:\n\n%s\n\nYour answer is posted to them on Slack as written.",
		who.known(), where, content(ev))
	question = pool.WithStyle(question, style) // a copy answers in the org's style too
	// Each agent is reached on its own, at once: one copy's slow answer must not use up another's time.
	type reached struct {
		queued bool
		err    *pool.Error
	}
	typingThread := cmp.Or(ev.ThreadTS, ev.TS)
	typingID := e.beginTyping(org, "", ev.Channel, typingThread, ev.TS, dm && !threaded, agents)
	results := make([]reached, len(agents))
	var wg sync.WaitGroup
	for i, id := range agents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// The org's front agent answers with its own tools, so it gets the message itself, as it was said,
			// and the images of one said to it.
			hire := hireAgent(id)
			prompt, asked := text, ask && !hire
			var files []pool.Attachment
			if e.host.AsApp(org, id) {
				given := ev
				if dm || mentioned {
					files = give(&given, team, "", shared)
				}
				prompt, asked = frontText(who, opened, note, "org", given), false
			}
			mark, watch := handOff, watch
			if hire {
				mark = nil
				// The 📨 for the other agents does not wait for what comes of the hire's.
				watch.Message = hireWatch + watch.Message
			}
			queued, perr := e.reach(e.asWriter(ctx, org, inst.AppID, "org", id, who, team, ev), cl, ev, threaded, org, id, asked, question, prompt, who.Name+" on Slack", watch, mark, files)
			results[i] = reached{queued, perr}
		}()
	}
	wg.Wait()
	// The asks may have used up the event's time; what's left to say to the person gets its own.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var failed, gone, deliveredAgents []string
	queued := 0
	for i, id := range agents {
		perr := results[i].err
		if perr == nil && results[i].queued {
			deliveredAgents = append(deliveredAgents, id)
			if !hireAgent(id) {
				queued++
			}
		}
		switch {
		case perr == nil:
		case perr.Code == "not_found":
			// The agent has ended. Say so once and stop routing here, rather than on every reply.
			gone = append(gone, id)
		default:
			e.host.Log().Info("slack delivery failed", "org", org, "agent", id, "err", perr.Message)
			failed = append(failed, fmt.Sprintf("`%s` (%s)", id, perr.Message))
		}
	}
	if len(gone) > 0 {
		if _, err := e.unroute(org, ev.Channel, ev.ThreadTS, dm, gone); err != nil {
			e.host.Log().Warn("slack unroute", "err", err)
		}
		notice(endedNotice(gone, len(gone) == len(agents)))
	}
	if len(failed) > 0 {
		notice("Not delivered to " + strings.Join(failed, ", ") + ".")
	}
	if handed.Load() && queued == 0 {
		react(ctx, "remove", reactDelivered)
	}
	if len(deliveredAgents) > 0 {
		e.startTyping(ctx, org, "", cl, ev.Channel, typingThread, typingID, "is typing…", deliveredAgents)
	} else {
		e.cancelTyping(ctx, org, typingID, cl)
	}
}

// notLinked is what someone hears in an org that lets only people who linked their account reach its agents.
const notLinked = "You haven't linked your Slack account to this Context Drop org, so agents won't see your messages. Link it in the org's console."

// What a person's message shows: handed to the agents, and taken in by one of them.
const (
	reactDelivered = "incoming_envelope"
	reactRead      = "eyes"
)

// hireWatch opens the name of a message as a Watch has it for a hire, in a conversation other agents hear too.
const hireWatch = "hire/"

// hireAgent reports whether an agent, by its full ID, is a hire.
func hireAgent(id string) bool {
	machine, _, ok := pool.SplitID(id)
	return ok && pool.IsAgentMachine(machine)
}

// watched names a Slack message, or the conversation it is in, for a Watch: its channel and timestamp
// (a conversation's thread, "" for none), and the app of the agent's own bot when it was said to one,
// which is who marks it and answers there.
func watched(channel, ts, app string) string {
	if app == "" {
		return channel + "/" + ts
	}
	return channel + "/" + ts + "/" + app
}

// unwatched reads what watched wrote.
func unwatched(s string) (channel, ts, app string) {
	channel, ts, _ = strings.Cut(s, "/")
	ts, app, _ = strings.Cut(ts, "/")
	return channel, ts, app
}

// Receipts tells people what came of their messages: 👀 on a message when an agent takes it in, and,
// once in a conversation, that an agent is slow to, or ended before it did. 📨 goes once every agent
// has done one or the other, when any took it in. What was said to an agent's own bot is marked and
// answered by that bot, under its name. A hire's message gets no mark. One watched with no conversation, which the
// hire overheard, tells nobody anything.
func (e *Ext) Receipts(ctx context.Context, org string, rs []sdk.Receipt) {
	// The org's app, or a bot by its app: nil where it has no token to speak with.
	type speaker struct {
		cl   Client
		name string // a bot's, for what it says of its agent
	}
	speakers := map[string]*speaker{}
	as := func(app string) *speaker {
		if s, ok := speakers[app]; ok {
			return s
		}
		var s *speaker
		if app == "" {
			if cl, _, perr := e.client(org); perr == nil {
				s = &speaker{cl: cl}
			}
		} else if b, err := e.botNamed(org, app); err == nil && b.TokenSealed != "" {
			if tok, err := e.host.Unseal(b.TokenSealed); err == nil {
				s = &speaker{cl: Client{Token: tok, Base: e.API}, name: b.Name}
			}
		}
		speakers[app] = s
		return s
	}
	post := func(conv, text string) error {
		channel, thread, app := unwatched(conv)
		s := as(app)
		if s == nil {
			return errors.New("no app to say it as")
		}
		args := map[string]any{"channel": channel, "text": text}
		if thread != "" {
			args["thread_ts"] = thread
		}
		_, err := s.cl.Call(ctx, "chat.postMessage", args)
		return err
	}
	slow := map[string][]sdk.Receipt{}
	var convs []string
	for _, r := range rs {
		channel, ts, app := unwatched(strings.TrimPrefix(r.Message, hireWatch))
		s := as(app)
		if s == nil {
			continue
		}
		react := func(method, name string) {
			_, _ = s.cl.Call(ctx, "reactions."+method, map[string]any{"channel": channel, "timestamp": ts, "name": name})
		}
		agentID := r.Agent
		hire := hireAgent(r.Agent)
		if s.name != "" {
			// People know a bot's agent by the bot's name.
			r.Agent = s.name
		}
		switch r.State {
		case sdk.ReceiptRead:
			if !hire {
				react("add", reactRead)
			}
		case sdk.ReceiptSlow:
			if r.Status == pool.StatusOffline {
				_, thread, _ := unwatched(r.Conversation)
				e.clearTypingReceipt(ctx, org, app, s.cl, channel, cmp.Or(thread, ts), ts, agentID)
			}
			if r.Conversation == "" {
				continue // said to nobody, as a message an agent overheard: there is no one to tell
			}
			if slow[r.Conversation] == nil {
				convs = append(convs, r.Conversation)
			}
			slow[r.Conversation] = append(slow[r.Conversation], r)
			continue
		case sdk.ReceiptEnded:
			_, endThread, _ := unwatched(r.Conversation)
			e.clearTypingReceipt(ctx, org, app, s.cl, channel, cmp.Or(endThread, ts), ts, agentID)
			if r.Conversation == "" {
				break // the same: no route to drop and no one to tell
			}
			if app != "" {
				// A bot has the one agent, so there is no route to drop: the conversation is told once, in
				// the words deliverToBot answers the next message there with.
				first := false
				err := e.withBot(org, app, func(b *Bot) error {
					if slices.Contains(b.EndedSaid, r.Conversation) {
						return errNoChange
					}
					b.EndedSaid, first = append(b.EndedSaid, r.Conversation), true
					return nil
				})
				if err == nil && first {
					said := fmt.Sprintf("%s's agent ended before it saw your message. `cdrop slack bots restart \"%s\" --agent <id>` points it at a new one.", s.name, s.name)
					if post(r.Conversation, said) != nil {
						// Not said after all: the next message that ends unseen there says it.
						_ = e.withBot(org, app, func(b *Bot) error {
							b.EndedSaid = slices.DeleteFunc(b.EndedSaid, func(c string) bool { return c == r.Conversation })
							return nil
						})
					}
				}
				break
			}
			_, thread, _ := unwatched(r.Conversation)
			// Slack's DM channels start with D; a DM is one conversation, threads and all (see unroute).
			dm := strings.HasPrefix(channel, "D")
			changed, err := e.unroute(org, channel, thread, dm, []string{r.Agent})
			if err != nil {
				e.host.Log().Warn("slack unroute", "err", err)
			}
			if changed {
				// Who is left to hear a reply, as deliver finds them.
				left := e.routed(org, channel, thread)
				if len(left) == 0 && dm {
					left = e.routed(org, channel, "")
				}
				_ = post(r.Conversation, unseenNotice(r.Agent, len(left) == 0))
			}
		}
		if !hire && r.Waiting == 0 && r.Read > 0 && r.Conversation != "" {
			react("remove", reactDelivered)
		}
	}
	for _, conv := range convs {
		lines := make([]string, len(slow[conv]))
		for i, r := range slow[conv] {
			lines[i] = slowNotice(r.Agent, r.Status)
		}
		_ = post(conv, strings.Join(lines, "\n"))
	}
}

// slowNotice says why an agent has not taken in a message yet, from what it is doing.
func slowNotice(agent, status string) string {
	switch status {
	case "working":
		return fmt.Sprintf("`%s` is busy with a long task and will see your message when it finishes.", agent)
	case "blocked":
		return fmt.Sprintf("`%s` is waiting on someone at its terminal (a permission prompt or a question) and will see your message after that.", agent)
	case pool.StatusOffline:
		return fmt.Sprintf("`%s` hasn't seen your message yet, and its machine is offline, so it can't say when it will.", agent)
	}
	return fmt.Sprintf("`%s` hasn't seen your message yet, though it doesn't look busy.", agent)
}

// unseenNotice tells a person that an agent ended before it saw their message; all is set when no
// agent is left in the conversation to hear them.
func unseenNotice(agent string, all bool) string {
	if all {
		return fmt.Sprintf("`%s` ended before it saw your message, so no agent will see replies here.", agent)
	}
	return fmt.Sprintf("`%s` ended before it saw your message and won't see replies here; the other agents still will.", agent)
}

// asks reports whether a person's message should be answered by a copy of the agent rather than
// queued for the agent itself, by the org's mode.
func (e *Ext) asks(ctx context.Context, org string, inst Workspace, text string) bool {
	if modeOf(inst) != ModeAuto || e.Classify == nil || strings.TrimSpace(text) == "" {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	q, err := e.Classify(cctx, text)
	if err != nil {
		e.host.Log().Info("slack classify failed, sending", "org", org, "err", err)
		return false
	}
	return q
}

// reach asks one agent's copy, when ask is set, and posts its answer; otherwise, or when the copy
// can't answer or the answer can't be posted, it queues the message for the agent itself, after
// handOff, when set, marks the message as handed over. It reports whether it queued it.
func (e *Ext) reach(ctx context.Context, cl Client, ev event, threaded bool, org, id string, ask bool, question, text, who string, watch sdk.Watch, handOff func(context.Context), files []pool.Attachment) (bool, *pool.Error) {
	if ask {
		actx, cancel := context.WithTimeout(ctx, pool.AskWait)
		answer, perr := e.host.Ask(actx, org, id, question, who)
		cancel()
		if perr == nil {
			pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			err := e.postAnswer(pctx, cl, ev, threaded, org, e.host.AgentName(org, id), id, answer)
			cancel()
			if err == nil {
				return false, nil
			}
			e.host.Log().Info("slack answer not posted, sending", "org", org, "agent", id, "err", err)
		} else if perr.Code == "not_found" {
			return false, perr
		} else {
			e.host.Log().Info("slack ask failed, sending", "org", org, "agent", id, "err", perr.Message)
		}
	}
	// A fresh deadline: a long ask must not leave the message nowhere.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if handOff != nil {
		handOff(dctx)
	}
	// It may answer where it was asked. That is so before the message is handed over: a hire
	// can be answering before the hand-over returns, and its answer must not be refused.
	e.host.Reached(org, id, ev.Channel)
	return true, e.host.DeliverWatched(dctx, org, id, text, who, watch, files...)
}

// postAnswer posts what a copy of an agent answered, under the agent's name, where the person asked.
func (e *Ext) postAnswer(ctx context.Context, cl Client, ev event, threaded bool, org, name, agent, answer string) error {
	if strings.TrimSpace(answer) == "" {
		answer = "_(no answer)_"
	}
	args := map[string]any{"channel": ev.Channel, "username": agentUsername(name, agent), "unfurl_links": false, "unfurl_media": false,
		"text": answer + "\n\n_— a copy of agent `" + agent + "` answered; the agent itself didn't see your message_"}
	if icon := e.agentIcon(ctx, org, agent); icon != "" {
		args["icon_url"] = icon
	}
	if threaded {
		args["thread_ts"] = ev.ThreadTS
	}
	at, err := post(ctx, cl, args)
	if err == nil && threaded {
		// The other agents in the thread hear the answer, as they hear anything an agent posts there.
		e.echo(ctx, org, ev.Channel, ev.ThreadTS, at.TS, agent, answer, ev.Text)
	}
	return err
}

// frontText is a person's message as the org's front agent gets it. The front agent answers with its
// own tools rather than a command, so it is given what those take: where an answer
// goes, and the channel and thread to read. A message in a channel is answered in a thread under it, and a DM in the DM. note,
// when set, says the message is addressed to someone else, and as is the app it came through, as react_slack takes it.
func frontText(w writer, opened, note, as string, ev event) string {
	where, thread := "a DM", ev.ThreadTS
	if thread == ev.TS {
		thread = ""
	}
	if ev.ChannelType != "im" {
		where = "<#" + ev.Channel + ">"
		if thread != "" && thread != ev.TS {
			where = "a thread in " + where
		}
		if thread == "" {
			thread = ev.TS
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Slack message from %s (user %s), in %s.\nto: %s\nchannel: %s\n", w.known(), w.ID, where, ref(ev.Channel, thread), ev.Channel)
	if thread != "" {
		fmt.Fprintf(&b, "thread: %s\n", thread)
	}
	fmt.Fprintf(&b, "ts: %s\nslack app: %s\n", ev.TS, as)
	if opened != "" {
		fmt.Fprintf(&b, "Agent %s last messaged this person in this DM, and may be waiting on this answer.\n", opened)
	}
	if note != "" {
		b.WriteString(note + "\n")
	}
	return b.String() + "\n" + content(ev)
}

// endedNotice tells a person, once, that agents in their conversation have ended; all is set when
// no agent is left there to hear them.
func endedNotice(gone []string, all bool) string {
	names := make([]string, len(gone))
	for i, id := range gone {
		names[i] = "`" + id + "`"
	}
	who, verb := strings.Join(names, ", "), "has"
	if len(gone) > 1 {
		verb = "have"
	}
	if all {
		return fmt.Sprintf("%s %s ended, so no agent will see replies here.", who, verb)
	}
	return fmt.Sprintf("%s %s ended and won't see replies here; the other agents still will.", who, verb)
}
