package slack

// Who hears what is said on Slack works like Slack's own notifications. An agent hears a DM to it, a
// mention of it, and every reply in a thread it is in, from people and from the other agents there.
// What nobody addressed to anyone in a channel stays there to be read, except that a persistent agent
// hears it when a small model finds it relevant to what the agent was told to do: in a channel someone
// invited the agent's own bot to, or, through the org's app in auto mode, in a channel it was given.

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"contextdrop.dev/context-drop/internal/extensions"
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

// ── channels: what a persistent agent overhears ────────────────────────────

// maxOverheard is how old a message may be when it is overheard: one Slack sends again much later, after
// the server was away, is no longer news to interrupt an agent with.
const maxOverheard = 10 * time.Minute

// overhear hands a channel message nobody addressed to anyone to the persistent agents that may hear it,
// when the model finds it relevant to what each was told to do. bot, when set, is the agent's own bot
// whose event this is: the agent alone may hear it, the bot having been invited to the channel, and it
// may answer in a thread under the message and nowhere else it was not given. A message that opens by
// asking that bot by name, as a person would without tagging it, it hears without the model. The org's
// app hears for the agents that were given the channel and have no bot of their own, since one with a bot
// hears what its bot is in.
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
	case stale(ev.TS, maxOverheard):
		e.count(org, via, notStale)
		return
	}
	member, ok := e.Member(org, ev.User)
	if !ok && e.restricted(org) {
		e.count(org, via, notSender)
		return
	}
	from := extensions.Sender{Machine: member.AddedBy, Channel: ev.Channel}
	if bot != nil {
		from.Invited = bot.Agent
	}
	var listeners []extensions.Listener
	for _, l := range e.host.Listeners(org, from) {
		if bot != nil && l.Agent != bot.Agent {
			continue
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
	if !ok {
		member = Member{Org: org, UserID: ev.User, Name: e.userName(ctx, cl, org, ev.User)}
	}
	byName := bot != nil && e.askedByName(org, ev.Text, bot)
	var wg sync.WaitGroup
	for _, l := range listeners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hear := byName
			if !hear {
				cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
				var err error
				hear, err = e.Relevant(cctx, l, ev.Text)
				cancel()
				if err != nil {
					e.host.Log().Info("slack relevance failed, not heard", "org", org, "agent", l.Agent, "err", err)
					e.count(org, via, notRelevanceError)
					return
				}
			}
			if !hear {
				e.count(org, via, notBelowThreshold)
				return
			}
			if bot != nil {
				// Its bot is in the thread under the message from now on: replies there reach the agent, and it
				// may answer there, though the channel itself stays as given.
				if err := e.overheardRoute(org, bot.AppID, ev.Channel, ev.TS, l.Agent); err != nil {
					e.host.Log().Warn("slack bot route", "err", err)
					e.count(org, via, notDelivered)
					return
				}
			}
			if perr := e.host.Deliver(ctx, org, l.Agent, overheardText(member, ev, byName), member.Name+" on Slack"); perr != nil {
				e.host.Log().Info("slack overheard not delivered", "org", org, "agent", l.Agent, "err", perr.Message)
				e.count(org, via, notDelivered)
				return
			}
			if byName {
				e.count(org, via, heardByName)
				return
			}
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
	heardByName       = "heard_by_name" // asked by name, so the model was not asked
	notBotInstalled   = "bot_not_installed"
	notSubtype        = "subtype"
	notThreadFollowed = "thread_not_followed"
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
	notDelivered      = "not_delivered"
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
	e.host.Log().Info("slack channel messages heard and not", args...)
}

// stale says a Slack timestamp is older than d, or not one.
func stale(ts string, d time.Duration) bool {
	sec, _, _ := strings.Cut(ts, ".")
	n, err := strconv.ParseInt(sec, 10, 64)
	return err != nil || time.Since(time.Unix(n, 0)) > d
}

// overheardText is a channel message as a persistent agent that overheard it gets it: with what its
// tools take to answer in a thread under it, and why it reached the agent at all.
func overheardText(m Member, ev event, byName bool) string {
	why := "overheard: nobody addressed it to you. It reached you because it looks like your business by what you were told to do. " +
		"Answer, in a thread under it, only if you can help; otherwise do nothing."
	if byName {
		why = "asking your bot by name, without tagging it. Answer in a thread under it."
	}
	return fmt.Sprintf("Slack message from %s (user %s) in <#%s>, %s\nchannel: %s\nthread: %s\nts: %s\n\n%s",
		m.Name, m.UserID, ev.Channel, why, ev.Channel, ev.TS, ev.TS, ev.Text)
}

// ── a channel message that asks a bot by name ──────────────────────────────

// People who don't tag a bot still ask it by name: "ops can you look at this". A message the bot overhears
// that opens that way is said to the bot, and its agent hears it without the model weighing it. Only the
// opening counts, and only when what follows the name asks something of it, so that "ops is down", "ops:
// down again", a quote, or a name in the middle of a sentence is still only overheard.

// greetings may come before the name: "hey ops, can you ...".
var greetings = []string{"hey", "hi", "hello", "yo"}

// askers, followed by "you", make what follows the name a request of it: "ops can you ...". "please"
// alone does too.
var askers = []string{"can", "could", "would", "will", "do", "did", "are", "have", "should"}

// minName is how many letters and digits a bot's name needs for a message to ask it by name: a shorter one
// opens ordinary sentences.
const minName = 3

// askedByName says text opens by asking bot by name, and no other bot of the org that might hear it
// shares that reading. The org's app is not one of them: it does not hear what is said to an agent's bot.
func (e *Ext) askedByName(org, text string, bot *Bot) bool {
	if !asksByName(text, bot.Name) {
		return false
	}
	st, err := e.get(org)
	if err != nil {
		return false
	}
	return !slices.ContainsFunc(st.Bots, func(b Bot) bool {
		return b.AppID != bot.AppID && !b.Archived && b.TokenSealed != "" && asksByName(text, b.Name)
	})
}

// asksByName says text opens by asking name something: an optional "@" and greeting, the name's words
// (spaces, hyphens and underscores alike, and only A to Z folded, so a look-alike letter is not the name),
// then, after a space, a comma or a colon, "please" or an asker and "you".
func asksByName(text, name string) bool {
	words := strings.FieldsFunc(asciiLower(name), isNameSpace)
	n := 0
	for _, w := range words {
		for _, r := range w {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				n++
			}
		}
	}
	if n < minName {
		return false
	}
	s := strings.TrimPrefix(strings.TrimLeftFunc(text, unicode.IsSpace), "@")
	if rest, ok := afterName(s, words); ok {
		return asks(rest)
	}
	g, rest, _ := strings.Cut(s, " ")
	if !slices.Contains(greetings, asciiLower(strings.TrimRight(g, ","))) {
		return false
	}
	rest, ok := afterName(strings.TrimPrefix(strings.TrimLeftFunc(rest, unicode.IsSpace), "@"), words)
	return ok && asks(rest)
}

// afterName returns what follows name's words at the start of s, when they are there and end at a space,
// a comma or a colon.
func afterName(s string, words []string) (string, bool) {
	for i, w := range words {
		if len(s) < len(w) || asciiLower(s[:len(w)]) != w {
			return "", false
		}
		s = s[len(w):]
		if i < len(words)-1 {
			t := strings.TrimLeftFunc(s, isNameSpace)
			if t == s {
				return "", false
			}
			s = t
		}
	}
	s = strings.TrimPrefix(strings.TrimPrefix(s, ","), ":")
	t := strings.TrimLeftFunc(s, unicode.IsSpace)
	return t, t != s
}

// asks says what follows a name asks something of it: "please ...", or "can you ...".
func asks(rest string) bool {
	f := strings.Fields(asciiLower(rest))
	for i := range f {
		f[i] = strings.TrimRight(f[i], ",.!?")
	}
	switch {
	case len(f) >= 2 && (f[0] == "please" || f[0] == "pls"):
		return true
	case len(f) >= 2 && slices.Contains(askers, f[0]) && (f[1] == "you" || f[1] == "u"):
		return true
	}
	return false
}

func isNameSpace(r rune) bool { return unicode.IsSpace(r) || r == '-' || r == '_' }

// asciiLower lowers A to Z alone, so that no other letter folds into one a name has.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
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
func (e *Ext) echo(org, channel, thread, ts, sender, text, question string) {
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
			e.host.Log().Warn("slack relay", "err", err)
			return
		}
		if n > maxRelay {
			e.host.Log().Info("slack relay stopped until a person speaks", "org", org, "channel", channel, "thread", thread, "agents", n)
			return
		}
	}
	name := e.host.AgentName(org, sender)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for _, id := range others {
			if perr := e.host.Deliver(ctx, org, id, e.echoText(org, id, sender, name, channel, thread, ts, text, question), name+" on Slack"); perr != nil {
				e.host.Log().Info("slack relay not delivered", "org", org, "agent", id, "err", perr.Message)
			}
		}
	}()
}

// echoText is another agent's message in a thread, as an agent there gets it. A persistent agent answers
// with its own tools, so it is given what those take; any other agent, the command.
func (e *Ext) echoText(org, to, from, name, channel, thread, ts, text, question string) string {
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
	if e.host.AsApp(org, to) {
		return fmt.Sprintf("Slack message from agent %s (%s) in %s. %s\nchannel: %s\nthread: %s\nts: %s\n\n%s", name, from, where, why, channel, thread, ts, text)
	}
	out := fmt.Sprintf("Slack message from agent %s (`%s`) in %s:\n\n%s\n\n%s Reply in the thread with: cdrop reply %s \"...\"",
		name, from, where, text, why, ref(channel, thread))
	return pool.WithStyle(out, e.host.Style(org))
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
		e.host.Log().Warn("slack relay", "err", err)
	}
}
