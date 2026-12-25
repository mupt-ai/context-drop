package slack

// Who hears what is said on Slack works like Slack's own notifications. An agent hears a DM to it, a
// mention of it, and every reply in a thread it is in, from people and from the other agents there.
// What nobody addressed to anyone in a channel stays there to be read, except that a hire
// hears it when a small model finds it is for the agent, a question or request it could take or its
// business by what it was told to do: in a channel someone invited the agent's own bot to, or, through the
// org's app in auto mode, in a channel it was given.

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// ── what a message is addressed to ─────────────────────────────────────────

// mentionPattern is a mention of a Slack user or bot in a message's text: <@U123> or <@U123|name>.
var mentionPattern = regexp.MustCompile(`<@([UW][A-Z0-9]+)(?:\|[^>]*)?>`)

// mentions are the users and bots a message mentions, once each, in order.
func mentions(text string) []string {
	var out []string
	for _, m := range mentionPattern.FindAllStringSubmatch(text, -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// elsewhere says whom a message is addressed to when it mentions someone and not self, the Slack user
// the agent hearing it is: an agent in a thread hears every reply there, and is told when one is for
// someone else. It is "" for a message that mentions no one, or mentions self.
func (e *Ext) elsewhere(ctx context.Context, cl Client, org, text, self string) string {
	ids := mentions(text)
	if len(ids) == 0 || (self != "" && slices.Contains(ids, self)) {
		return ""
	}
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = "@" + e.userName(ctx, cl, org, id)
	}
	return fmt.Sprintf("It is addressed to %s, not to you: answer only if you have something they need.", strings.Join(names, ", "))
}

// ── channels: what a hire overhears ────────────────────────────

// maxOverheard is how old a message may be when it is overheard: one Slack sends again much later, after
// the server was away, is no longer news to interrupt an agent with.
const maxOverheard = 10 * time.Minute

// overhear hands a channel message nobody tagged anyone in to the hires that may hear it, when
// the model finds it is for each (see classify.go). bot, when set, is the agent's own bot
// whose event this is: the agent alone may hear it, the bot having been invited to the channel, and it
// may answer in a thread under the message and nowhere else it was not given. The org's app hears for the
// agents that were given the channel and have no bot of their own, since one with a bot hears what its
// bot is in.
func (e *Ext) overhear(ctx context.Context, org string, cl Client, ev event, bot *Bot) {
	via := viaApp
	if bot != nil {
		via = viaBot
	}
	switch {
	case e.Relevant == nil:
		e.count(org, via, notNoModel)
		return
	case strings.TrimSpace(ev.Text) == "":
		e.count(org, via, notNoText)
		return
	case len(mentions(ev.Text)) > 0:
		e.count(org, via, notMentions)
		return
	case quotedOnly(ev.Text):
		e.count(org, via, notQuoted)
		return
	case stale(ev.TS, maxOverheard):
		e.count(org, via, notStale)
		return
	}
	member, ok := e.Member(org, ev.User)
	if !ok && e.restricted(org) {
		e.count(org, via, notSender)
		return
	}
	from := extensionapi.Sender{Machine: member.AddedBy, Channel: ev.Channel, ReadTool: "read_slack"}
	if bot != nil {
		from.Invited = bot.Agent
	}
	var listeners []extensionapi.Listener
	for _, l := range e.shost.Listeners(ctx, org, from) {
		if bot != nil && l.Agent != bot.Agent {
			continue
		}
		if bot != nil && !strings.EqualFold(bot.Name, l.Name) {
			l.Handle = bot.Name
		}
		if _, _, hasBot := e.botFor(org, l.Agent); bot == nil && hasBot {
			continue
		}
		listeners = append(listeners, l)
	}
	if len(listeners) == 0 {
		e.count(org, via, notListener)
		return
	}
	app := ""
	if bot != nil {
		app = bot.AppID
	}
	release, _ := e.hold(ctx, org, app, ev, false)
	defer release()
	if !ok {
		member = Member{Org: org, UserID: ev.User, Name: e.userName(ctx, cl, org, ev.User)}
	}
	// The app or bot that heard the message marks it: 📨 once an agent has it queued, and 👀 beside it when
	// one takes it in (see Receipts). A message no agent was handed gets no mark. 📨 goes on only after a
	// hand-over succeeds, so the agent may take the message in first; 📨 is never taken off, so neither
	// order leaves a wrong mark, however many agents are handed it and whenever. Nobody asked the agents,
	// so the watch names no conversation: the channel hears nothing of an agent slow to take it in, or
	// ended first.
	watch := extensionapi.Watch{Message: watched(ev.Channel, ev.TS, app)}
	var queued sync.Once
	var wg sync.WaitGroup
	for _, l := range listeners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			hear, why, err := e.Relevant(cctx, l, ev.Text)
			cancel()
			if err != nil {
				e.log().Info("slack relevance failed, not heard", "org", org, "agent", l.Agent, "err", err)
				e.count(org, via, notRelevanceError)
				return
			}
			if !hear {
				e.count(org, via, cmp.Or(why, notBelowThreshold))
				return
			}
			if bot != nil {
				// Its bot is in the thread under the message from now on: replies there reach the agent, and it
				// may answer there, though the channel itself stays as given.
				if err := e.overheardRoute(org, bot.AppID, ev.Channel, ev.TS, l.Agent); err != nil {
					e.log().Warn("slack bot route", "err", err)
					e.count(org, via, notDelivered)
					return
				}
			}
			if perr := e.handOver(e.asPerson(ctx, org, ev), org, l.Agent, app, ev, overheardText(member, ev), member.Name+" on Slack", watch); perr != nil {
				e.log().Info("slack overheard not delivered", "org", org, "agent", l.Agent, "err", perr.Message)
				e.count(org, via, notDelivered)
				return
			}
			queued.Do(func() {
				_, _ = cl.Call(ctx, "reactions.add", map[string]any{"channel": ev.Channel, "timestamp": ev.TS, "name": reactDelivered})
			})
			e.count(org, via, heardIt)
		}()
	}
	wg.Wait()
}

// ── why a channel message was heard or not, counted ────────────────────────

// Most of the gates between a person's channel message and an agent drop it without a word, as they
// should: an agent hears only what is its business. So that "it didn't answer" can be told apart from
// "it never heard", each org counts what came of its channel messages by reason alone, and logs the counts
// at most once every HeardEvery. The counts carry no text, IDs, names, prompts or scores.

// The ways in: an agent's own bot, or the org's app.
const (
	viaBot = "bot"
	viaApp = "app"
)

// What came of a channel message, for one agent that might have heard it.
const (
	heardIt           = "heard"
	notBotInstalled   = "bot_not_installed"
	notSubtype        = "subtype"
	notThreadFollowed = "thread_not_followed"
	notEditFollowed   = "edit_not_followed"
	notArchived       = "bot_archived"
	notNoAgent        = "bot_without_agent"
	notSlackConnect   = "slack_connect"
	notOtherWorkspace = "other_workspace"
	notNoModel        = "no_relevance_model"
	notNoText         = "no_text"
	notMentions       = "mentions_someone"
	notStale          = "stale"
	notSender         = "sender_not_linked"
	notListener       = "no_listener"
	notRelevanceError = "relevance_error"
	notBelowThreshold = "below_threshold"
	notQuoted         = "quoted"
	notDelivered      = "not_delivered"
	// What the model made of a message it was asked about (see classify.go).
	notElsewhere = "addressed_elsewhere"
	notRetold    = "retells_someone"
	notSocial    = "social"
	notAsked     = "asks_nothing"
	notItsJob    = "outside_its_job"
)

// tally is each org's counts since they were last logged.
type tally struct {
	mu     sync.Mutex
	counts map[string]map[string]int // org → "bot.below_threshold" → n
	logged map[string]time.Time
}

// count adds one to what came of a channel message in an org, and logs the org's counts when HeardEvery
// has gone by since they last were: the first message after a quiet spell is logged at once.
func (e *Ext) count(org, via, reason string) {
	every := e.HeardEvery
	if every <= 0 {
		every = time.Minute
	}
	t := &e.heard
	t.mu.Lock()
	if t.counts == nil {
		t.counts, t.logged = map[string]map[string]int{}, map[string]time.Time{}
	}
	if t.counts[org] == nil {
		t.counts[org] = map[string]int{}
	}
	t.counts[org][via+"."+reason]++
	var out map[string]int
	if now := time.Now(); now.Sub(t.logged[org]) >= every {
		out = t.counts[org]
		delete(t.counts, org)
		t.logged[org] = now
	}
	t.mu.Unlock()
	if out == nil {
		return
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	args := []any{"org", org}
	for _, k := range keys {
		args = append(args, k, out[k])
	}
	e.log().Info("slack channel messages heard and not", args...)
}

// quotedOnly says every line of a message is a quote of someone (Slack's "> "): it says nothing itself.
func quotedOnly(text string) bool {
	quoted := false
	for _, line := range strings.Split(text, "\n") {
		switch line = strings.TrimSpace(line); {
		case line == "":
		case strings.HasPrefix(line, "&gt;"):
			quoted = true
		default:
			return false
		}
	}
	return quoted
}

// stale says a Slack timestamp is older than d, or not one.
func stale(ts string, d time.Duration) bool {
	sec, _, _ := strings.Cut(ts, ".")
	n, err := strconv.ParseInt(sec, 10, 64)
	return err != nil || time.Since(time.Unix(n, 0)) > d
}

// overheardText is a channel message as a hire that overheard it gets it: with what its
// tools take to answer in a thread under it, and why it reached the agent at all.
func overheardText(m Member, ev event) string {
	return fmt.Sprintf("Slack message from %s (user %s) in <#%s>, overheard: nobody tagged anyone in it. It reached you because it looks like "+
		"a question or request to whoever is there that you could take, or your business by what you were told to do. Answer, in a thread "+
		"under it, only if it is for you and you can help; otherwise do nothing.\n"+
		"channel: %s\nthread: %s\nts: %s\n\n%s", m.Name, m.UserID, ev.Channel, ev.Channel, ev.TS, ev.TS, content(ev))
}

// ── threads: agents hear each other ────────────────────────────────────────

// maxRelay is how many agents' messages in a row a thread carries to the other agents in it before a
// person speaks there again: agents answering each other stop there rather than going on forever.
const maxRelay = 3

// Relay counts the agents' messages in a row in one thread since a person last spoke there.
type Relay struct {
	Channel string    `json:"channel"`
	TS      string    `json:"ts"`
	N       int       `json:"n"`
	At      time.Time `json:"at"`
}

// echo hands what an agent posted in a thread to the other agents in that thread, as a person's reply
// there is handed to them all, until maxRelay of the agents' messages in a row have been. question is
// set when a copy of the agent posted text, answering a person's question there in auto mode: that is
// an answer to the person, not a turn in agents talking to each other, so it does not count.
func (e *Ext) echo(ctx context.Context, org, channel, thread, ts, sender, text, question string) {
	if sender == "" || thread == "" {
		return
	}
	others := slices.DeleteFunc(e.inThread(org, channel, thread), func(a string) bool { return a == sender })
	if len(others) == 0 {
		return
	}
	if question == "" {
		n, err := e.relayed(org, channel, thread)
		if err != nil {
			e.log().Warn("slack relay", "err", err)
			return
		}
		if n > maxRelay {
			e.log().Info("slack relay stopped until a person speaks", "org", org, "channel", channel, "thread", thread, "agents", n)
			return
		}
	}
	name := e.shost.AgentName(ctx, org, sender)
	// The agent's post was its message; each copy handed on repeats it.
	bg := extensionapi.WithRelay(context.WithoutCancel(ctx))
	go func() {
		dctx, cancel := context.WithTimeout(bg, time.Minute)
		defer cancel()
		for _, id := range others {
			if perr := e.shost.Deliver(dctx, org, id, e.echoText(dctx, org, id, sender, name, channel, thread, ts, text, question), name+" on Slack"); perr != nil {
				e.log().Info("slack relay not delivered", "org", org, "agent", id, "err", perr.Message)
			}
		}
	}()
}

// echoText is another agent's message in a thread, as an agent there gets it. A hire answers
// with its own tools, so it is given what those take; any other agent, the command.
func (e *Ext) echoText(ctx context.Context, org, to, from, name, channel, thread, ts, text, question string) string {
	where := "a thread you are in, in <#" + channel + ">"
	if strings.HasPrefix(channel, "D") {
		where = "a thread you are in, in a DM"
	}
	why := "It is another agent's, not a person's: answer only if it asks you something or you have something it needs."
	if question != "" {
		name = "a copy of " + name
		why = fmt.Sprintf("A copy of that agent answered a person's question in the thread, %q, for it; the agent itself has not seen "+
			"the question or this answer. Answer only if you have something to add for the person.", question)
	}
	if e.shost.AsApp(ctx, org, to) {
		return fmt.Sprintf("Slack message from agent %s (%s) in %s. %s\nchannel: %s\nthread: %s\nts: %s\n\n%s", name, from, where, why, channel, thread, ts, text)
	}
	out := fmt.Sprintf("Slack message from agent %s (`%s`) in %s:\n\n%s\n\n%s Reply in the thread with: cdrop reply %s \"...\"",
		name, from, where, text, why, ref(channel, thread))
	return pool.WithStyle(out, e.shost.Style(ctx, org))
}

// inThread are the agents in a thread: those the org's app routes its replies to, and the agents of the
// bots in it.
func (e *Ext) inThread(org, channel, thread string) []string {
	st, _ := e.get(org)
	var out []string
	for _, r := range st.Routes {
		if r.Channel != channel || r.TS != thread || time.Since(r.At) > routeTTL {
			continue
		}
		for _, a := range r.Agents {
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// relayed counts one more agent's message in a row in a thread, and returns how many there are now.
func (e *Ext) relayed(org, channel, thread string) (int, error) {
	n := 0
	err := e.update(org, func(st *state) error {
		now := time.Now().UTC()
		st.Relays = slices.DeleteFunc(st.Relays, func(r Relay) bool { return now.Sub(r.At) > routeTTL })
		for i := range st.Relays {
			if r := &st.Relays[i]; r.Channel == channel && r.TS == thread {
				r.N++
				r.At, n = now, r.N
				return nil
			}
		}
		st.Relays = append(st.Relays, Relay{Channel: channel, TS: thread, N: 1, At: now})
		n = 1
		return nil
	})
	return n, err
}

// personSpoke starts a thread's count of agents' messages in a row again: a person said something there.
func (e *Ext) personSpoke(org, channel, thread string) {
	here := func(r Relay) bool { return r.Channel == channel && r.TS == thread }
	if st, err := e.get(org); err != nil || !slices.ContainsFunc(st.Relays, here) {
		return
	}
	if err := e.update(org, func(st *state) error {
		st.Relays = slices.DeleteFunc(st.Relays, here)
		return nil
	}); err != nil {
		e.log().Warn("slack relay", "err", err)
	}
}
