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
// may answer in a thread under the message and nowhere else it was not given. The org's app hears for the
// agents that were given the channel and have no bot of their own, since one with a bot hears what its
// bot is in.
func (e *Ext) overhear(ctx context.Context, org string, cl Client, ev event, bot *Bot) {
	if e.Relevant == nil || strings.TrimSpace(ev.Text) == "" || len(mentions(ev.Text)) > 0 || stale(ev.TS, maxOverheard) {
		return
	}
	member, ok := e.Member(org, ev.User)
	if !ok && e.restricted(org) {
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
		return
	}
	if !ok {
		member = Member{Org: org, UserID: ev.User, Name: e.userName(ctx, cl, org, ev.User)}
	}
	var wg sync.WaitGroup
	for _, l := range listeners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			hear, err := e.Relevant(cctx, l, ev.Text)
			cancel()
			if err != nil {
				e.host.Log().Info("slack relevance failed, not heard", "org", org, "agent", l.Agent, "err", err)
				return
			}
			if !hear {
				return
			}
			if bot != nil {
				// Its bot is in the thread under the message from now on: replies there reach the agent, and it
				// may answer there, though the channel itself stays as given.
				if err := e.overheardRoute(org, bot.AppID, ev.Channel, ev.TS, l.Agent); err != nil {
					e.host.Log().Warn("slack bot route", "err", err)
					return
				}
			}
			if perr := e.host.Deliver(ctx, org, l.Agent, overheardText(member, ev), member.Name+" on Slack"); perr != nil {
				e.host.Log().Info("slack overheard not delivered", "org", org, "agent", l.Agent, "err", perr.Message)
			}
		}()
	}
	wg.Wait()
}

// stale says a Slack timestamp is older than d, or not one.
func stale(ts string, d time.Duration) bool {
	sec, _, _ := strings.Cut(ts, ".")
	n, err := strconv.ParseInt(sec, 10, 64)
	return err != nil || time.Since(time.Unix(n, 0)) > d
}

// overheardText is a channel message as a persistent agent that overheard it gets it: with what its
// tools take to answer in a thread under it, and why it reached the agent at all.
func overheardText(m Member, ev event) string {
	return fmt.Sprintf("Slack message from %s (user %s) in <#%s>, overheard: nobody addressed it to you. It reached you because it looks like "+
		"your business by what you were told to do. Answer, in a thread under it, only if you can help; otherwise do nothing.\n"+
		"channel: %s\nthread: %s\nts: %s\n\n%s", m.Name, m.UserID, ev.Channel, ev.Channel, ev.TS, ev.TS, ev.Text)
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
