package orgserver

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// heard returns what the laptop's agent was handed that holds text.
func (f *fakeMachine) heard(agent, text string) []pool.LocalSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []pool.LocalSend
	for _, s := range f.sent {
		if s.ID == agent && strings.Contains(s.Text, text) {
			out = append(out, s)
		}
	}
	return out
}

// Agents in a thread hear each other there, as they hear the people in it, until three of their messages
// in a row have gone by with no person speaking. Every reply in the thread reaches every agent in it, and
// one meant for someone else says so.
func TestAgentsInAThreadHearEachOtherUntilAPersonHasToSpeak(t *testing.T) {
	o, _, laptop, c := slackOrg(t)
	ctx := context.Background()
	laptop.mu.Lock()
	laptop.agents = append(laptop.agents, agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z"))
	laptop.mu.Unlock()
	waitFor(t, "the second agent", func() bool { return len(o.server.agents("acme")) == 2 })
	out, err := c.Send(ctx, pool.SendRequest{Slack: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	thread := out.Results[0].ID
	post := func(agent, text string) {
		t.Helper()
		if _, err := c.Send(ctx, pool.SendRequest{Slack: thread, Text: text, Agent: agent}); err != nil {
			t.Fatal(err)
		}
	}
	other := map[string]string{"cc-00000001": "cc-00000002", "cc-00000002": "cc-00000001"}
	// Three agents' messages in a row each reach the other agent, with where to answer.
	for i, agent := range []string{"cc-00000002", "cc-00000001", "cc-00000002"} {
		text := "relay " + string(rune('1'+i))
		post(agent, text)
		waitFor(t, "the other agent to hear "+text, func() bool { return len(laptop.heard(other[agent], text)) == 1 })
		if got := laptop.heard(other[agent], text)[0].Text; !strings.Contains(got, "from agent") || !strings.Contains(got, "cdrop reply "+thread) {
			t.Fatalf("%s was handed %q, want who said it and how to answer in the thread", other[agent], got)
		}
	}
	// The fourth is not handed on: agents answering each other stop until a person speaks.
	post("cc-00000001", "relay 4")
	time.Sleep(300 * time.Millisecond)
	if got := laptop.heard("cc-00000002", "relay 4"); len(got) != 0 {
		t.Fatalf("the fourth agent message in a row was handed on: %v", got)
	}

	// A person speaks, to someone else: both agents hear it, told it is not for them.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "<@U0000BOB> can you approve?", "channel": "C0000DEP",
		"channel_type": "channel", "ts": "1700000050.000000", "thread_ts": strings.TrimPrefix(thread, "slack:C0000DEP/")})
	for _, agent := range []string{"cc-00000001", "cc-00000002"} {
		waitFor(t, agent+" to hear the person", func() bool { return len(laptop.heard(agent, "can you approve?")) == 1 })
		if got := laptop.heard(agent, "can you approve?")[0].Text; !strings.Contains(got, "not to you") {
			t.Fatalf("%s was handed %q, want it told the reply is for someone else", agent, got)
		}
	}
	// And the agents hear each other again.
	post("cc-00000002", "relay 5")
	waitFor(t, "the agents to hear each other again", func() bool { return len(laptop.heard("cc-00000001", "relay 5")) == 1 })
}

// In auto mode a copy of each agent in a thread answers a person's question there, and each agent hears
// what the other's copy answered, as it hears anything an agent posts in the thread.
func TestAgentsInAThreadHearTheAnswersTheirCopiesGave(t *testing.T) {
	o, _, laptop, c, ext := slackOrgExt(t)
	ctx := context.Background()
	laptop.mu.Lock()
	laptop.agents = append(laptop.agents, agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z"))
	laptop.mu.Unlock()
	waitFor(t, "the second agent", func() bool { return len(o.server.agents("acme")) == 2 })
	out, err := c.Send(ctx, pool.SendRequest{Slack: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	thread := out.Results[0].ID
	if _, err := c.Send(ctx, pool.SendRequest{Slack: thread, Text: "I'm on it too", Agent: "cc-00000002"}); err != nil {
		t.Fatal(err)
	}
	ext.Classify = func(context.Context, string) (bool, error) { return true, nil }
	slackMode(t, c, slack.ModeAuto)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "which region?", "channel": "C0000DEP", "channel_type": "channel",
		"ts": "1700000060.000000", "thread_ts": strings.TrimPrefix(thread, "slack:C0000DEP/")})
	other := map[string]string{"cc-00000001": "cc-00000002", "cc-00000002": "cc-00000001"}
	for agent, them := range other {
		waitFor(t, agent+" to hear the other's copy", func() bool { return len(laptop.heard(agent, "a copy of "+them+" says: ")) == 1 })
		if got := laptop.heard(agent, "a copy of "+them+" says: ")[0].Text; !strings.Contains(got, `answered a person's question in the thread, "which region?"`) {
			t.Fatalf("%s was handed %q, want it told a copy answered the person's question", agent, got)
		}
	}
	// The copies answered the person; they are not agents talking to each other, so the agents still have
	// their three messages in a row.
	for i, agent := range []string{"cc-00000001", "cc-00000002", "cc-00000001"} {
		text := "after " + string(rune('1'+i))
		if _, err := c.Send(ctx, pool.SendRequest{Slack: thread, Text: text, Agent: agent}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the other agent to hear "+text, func() bool { return len(laptop.heard(other[agent], text)) == 1 })
	}
}

// slackTS is a Slack timestamp for now, the nth in a test, so each message is its own.
func slackTS(n int) string { return fmt.Sprintf("%d.%06d", time.Now().Unix(), n) }

// Through the org's app, a persistent agent overhears what nobody addressed to anyone only in auto mode,
// only in the channels it was given, and only what the model finds is its business by its prompt. It
// answers in a thread under it.
func TestAPersistentAgentOverhearsOnlyItsBusinessInItsChannels(t *testing.T) {
	o := staffedOrg(t)
	var mu sync.Mutex
	var weighed []string
	o.ext.Relevant = func(_ context.Context, l extensions.Listener, text string) (bool, string, error) {
		mu.Lock()
		weighed = append(weighed, l.Name+": "+l.Prompt)
		mu.Unlock()
		return strings.Contains(text, "deploy"), "", nil
	}
	prompt := "You watch deploys."
	o.create(t, o.c, persistent.Settings{Name: "ops", Channels: []string{"C0000DEP"}, Prompt: &prompt})
	event := func(id, channel, text, ts string) {
		t.Helper()
		o.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": channel, "channel_type": "channel", "ts": ts})
	}
	// In send mode, a channel the org's app is in is only read.
	event("E1", "C0000DEP", "the deploy is failing", slackTS(1))
	time.Sleep(300 * time.Millisecond)
	if len(o.posts()) != 0 {
		t.Fatalf("it answered %v in send mode", o.posts())
	}

	slackMode(t, o.c, slack.ModeAuto)
	event("E2", "C0000DEP", "lunch?", slackTS(2))                                                                         // not its business
	event("E3", "C0000OTH", "the deploy is failing", slackTS(3))                                                          // not its channel
	event("E4", "C0000DEP", "<@U0000BOB> the deploy is failing", slackTS(4))                                              // said to someone
	event("E5", "C0000DEP", "the deploy failed an hour ago", fmt.Sprintf("%d.000000", time.Now().Add(-time.Hour).Unix())) // Slack sending it again, late
	ts := slackTS(6)
	event("E6", "C0000DEP", "the deploy is failing again", ts)
	waitFor(t, "the answer to what it overheard", func() bool { return len(o.posts()) == 1 })
	time.Sleep(300 * time.Millisecond)
	posts := o.posts()
	if len(posts) != 1 || posts[0]["channel"] != "C0000DEP" || posts[0]["thread_ts"] != ts || posts[0]["text"] != "you said: the deploy is failing again" {
		t.Fatalf("it posted %v, want one answer, in a thread under the message its business", posts)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(weighed, "ops: You watch deploys.") {
		t.Fatalf("the model weighed %q, want the message against the agent's prompt", weighed)
	}
}

// ownBot gives a persistent agent a bot of its own, installed in the workspace, and returns its app ID.
func (o *staffed) ownBot(t *testing.T, agent string) string {
	t.Helper()
	if err := o.c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Ops", Persistent: agent}).Bots[0]
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	return made.AppID
}

// Inviting an agent's own bot to a channel is all it takes for the agent to hear what is its business there:
// not the org's app installed, not auto mode, not the channel given. Slack tells a bot only what is said
// where it was invited, so that is where it hears, and only its agent hears it, though another agent was
// given every channel. It answers in the thread under what it overheard, and replies there reach it. The
// invitation gives it the channel too, to post at the top of and read, through its bot; a channel the bot
// is not in stays closed to it.
func TestAnAgentsOwnBotInvitedToAChannelLetsItAloneOverhearIt(t *testing.T) {
	o := newStaffed(t, false)
	var mu sync.Mutex
	var weighed []string
	o.ext.Relevant = func(_ context.Context, l extensions.Listener, text string) (bool, string, error) {
		mu.Lock()
		weighed = append(weighed, l.Name)
		mu.Unlock()
		return strings.Contains(text, "deploy"), "", nil
	}
	prompt := "You watch deploys."
	ops := o.create(t, o.c, persistent.Settings{Name: "ops", Prompt: &prompt})
	o.create(t, o.c, persistent.Settings{Name: "watch", Channels: []string{persistent.All}, Prompt: &prompt})
	app := o.ownBot(t, "ops")
	var st slack.Status
	if err := o.c.Post(context.Background(), "slack/status", struct{}{}, &st); err != nil || st.Installed || st.Mode == slack.ModeAuto {
		t.Fatalf("status %+v %v, want the org's app not installed, nor auto mode", st, err)
	}
	hear := func(id, text, ts string, env map[string]any) {
		t.Helper()
		ev := map[string]any{"type": "message", "user": "U0000ALX", "text": text, "channel": "C0000DEP", "channel_type": "channel", "ts": ts}
		full := map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": app, "event_id": id, "event": ev}
		for k, v := range env {
			full[k] = v
		}
		if code := o.botEventFrom(t, app, "own-signing", full); code != http.StatusOK {
			t.Fatalf("event %s: %d", id, code)
		}
	}
	hear("E1", "lunch?", slackTS(1), nil)                                                                           // not its business
	hear("E2", "<@U0000BOB> the deploy is failing", slackTS(2), nil)                                                // said to someone
	hear("E3", "the deploy failed an hour ago", fmt.Sprintf("%d.000000", time.Now().Add(-time.Hour).Unix()), nil)   // late
	hear("E4", "the deploy is failing in Slack Connect", slackTS(4), map[string]any{"is_ext_shared_channel": true}) // shared with another org
	hear("E5", "the deploy is failing in their workspace", slackTS(5), map[string]any{"team_id": "T2"})             // not the bot's workspace
	ts := slackTS(6)
	hear("E6", "the deploy is failing", ts, nil)
	waitFor(t, "the answer to what it overheard", func() bool { return len(o.posts()) == 1 })
	time.Sleep(300 * time.Millisecond)
	posts := o.posts()
	if len(posts) != 1 || posts[0]["channel"] != "C0000DEP" || posts[0]["thread_ts"] != ts || posts[0]["text"] != "you said: the deploy is failing" {
		t.Fatalf("it posted %v, want one answer, in a thread under the message its business", posts)
	}
	if a := o.slack.auths("chat.postMessage"); a[len(a)-1] != "Bearer xoxb-own" {
		t.Fatalf("answered as %s, want its own bot", a[len(a)-1])
	}
	mu.Lock()
	if slices.Contains(weighed, "watch") {
		t.Fatalf("the model weighed %q, want only ops, whose bot heard it", weighed)
	}
	mu.Unlock()

	// A reply in the thread reaches it, and it answers there.
	hear("E7", "is it the migration?", slackTS(7), map[string]any{"event": map[string]any{"type": "message", "user": "U0000ALX", "text": "is it the migration?",
		"channel": "C0000DEP", "channel_type": "channel", "ts": slackTS(7), "thread_ts": ts}})
	waitFor(t, "the answer in the thread", func() bool { return len(o.posts()) == 2 })
	if p := o.posts()[1]; p["thread_ts"] != ts || p["text"] != "you said: is it the migration?" {
		t.Fatalf("it posted %v, want its answer in the thread", p)
	}
	// The bot is in the channel, so the agent posts at the top of it and reads it, though it was not given
	// it and the org's app is not installed: both through its bot.
	o.slack.mu.Lock()
	o.slack.invited = []string{"C0000DEP"}
	o.slack.mu.Unlock()
	ask := func(id, text string, n int) {
		t.Helper()
		hear(id, text, slackTS(n), map[string]any{"event": map[string]any{"type": "message", "user": "U0000ALX", "text": text,
			"channel": "C0000DEP", "channel_type": "channel", "ts": slackTS(n), "thread_ts": ts}})
	}
	toolSaid := func(what, tool, text string) {
		t.Helper()
		waitFor(t, what, func() bool {
			res, err := o.c.Read(context.Background(), ops, pool.ReadOptions{})
			return err == nil && slices.ContainsFunc(res.Entries, func(e pool.Entry) bool {
				return strings.HasPrefix(e.Text, "tool "+tool+": ") && strings.Contains(e.Text, text)
			})
		})
	}
	ask("E8", "post in C0000DEP: all clear", 8)
	waitFor(t, "the post at the top of the channel", func() bool { return len(o.posts()) == 3 })
	if p := o.posts()[2]; p["channel"] != "C0000DEP" || p["thread_ts"] != nil || p["text"] != "all clear" {
		t.Fatalf("it posted %v, want all clear at the top of the channel", p)
	}
	if a := o.slack.auths("chat.postMessage"); a[len(a)-1] != "Bearer xoxb-own" {
		t.Fatalf("posted as %s, want its own bot", a[len(a)-1])
	}
	ask("E9", "read C0000DEP", 9)
	toolSaid("the channel read", "read_slack", "ship it")
	if a := o.slack.auths("conversations.history"); len(a) != 1 || a[0] != "Bearer xoxb-own" {
		t.Fatalf("read with %v, want its own bot", a)
	}
	// A channel its bot is not in, it was not given: posting there and reading it are refused.
	ask("E10", "post in C0000OTH: hello", 10)
	toolSaid("posting where the bot is not refused", "message_slack", "was not given Slack channel C0000OTH")
	ask("E11", "read C0000OTH", 11)
	toolSaid("reading where the bot is not refused", "read_slack", "was not given Slack channel C0000OTH")
	if len(o.posts()) != 3 || len(o.slack.called("conversations.history")) != 1 {
		t.Fatalf("it posted %v and read %d times, want nothing in C0000OTH", o.posts(), len(o.slack.called("conversations.history")))
	}
	// Nor does the thread get round a tool taken away.
	if err := o.c.Post(context.Background(), "agents/edit", persistent.Settings{Name: "ops", Deny: []string{"message_slack"}}, nil); err != nil {
		t.Fatal(err)
	}
	ask("E12", "still failing?", 12)
	waitFor(t, "the thread refused once message_slack is taken away", func() bool {
		res, err := o.c.Read(context.Background(), ops, pool.ReadOptions{})
		return err == nil && slices.ContainsFunc(res.Entries, func(e pool.Entry) bool {
			return strings.HasPrefix(e.Text, "tool message_slack: ") && (strings.Contains(e.Text, "was not given message_slack") || strings.Contains(e.Text, "no such tool"))
		})
	})
	if len(o.posts()) != 3 {
		t.Fatalf("it posted %v, want nothing once message_slack is taken away", o.posts())
	}
}

// Who may reach an agent holds for what its bot overhears: in an org open only to linked people, someone
// not linked is not heard. The org's app does
// not hear for an agent with a bot of its own, though it was given the channel, and an archived bot hears
// nothing.
func TestWhatAnAgentsOwnBotOverhearsIsOnlyFromWhoMayReachIt(t *testing.T) {
	o := newStaffed(t, true)
	o.ext.Relevant = func(context.Context, extensions.Listener, string) (bool, string, error) { return true, "", nil }
	prompt := "You watch deploys."
	o.create(t, o.c, persistent.Settings{Name: "ops", Channels: []string{"C0000DEP"}, Prompt: &prompt})
	app := o.ownBot(t, "ops")
	event := func(id, user, text, ts string) {
		t.Helper()
		o.botEvent(t, app, "own-signing", id, map[string]any{"type": "message", "user": user, "text": text, "channel": "C0000DEP", "channel_type": "channel", "ts": ts})
	}
	// The console says the org's app hears nothing in send mode, but agents' own bots hear where invited.
	for _, f := range o.ext.Summary(context.Background(), "acme").Facts {
		if f.Label == "Channel Messages Nobody Tagged" && f.Value != "Heard Where Agents' Bots Are Invited; Not Through the Org's App (Auto Mode Off)" {
			t.Fatalf("console says channels are %q, want only agents' bots heard", f.Value)
		}
	}
	restrict(t, o.c)
	event("E1", "U0000EVE", "the deploy is failing, says someone not linked", slackTS(1))
	slackMode(t, o.c, slack.ModeAuto)
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "the deploy is failing, to the org's app", "channel": "C0000DEP", "channel_type": "channel", "ts": slackTS(2)})
	time.Sleep(300 * time.Millisecond)
	if len(o.posts()) != 0 {
		t.Fatalf("it answered %v, want nothing from someone not linked, nor through the org's app", o.posts())
	}
	if err := o.c.Post(context.Background(), "slack/members", map[string]string{"op": "add", "user": "U0000ALX"}, nil); err != nil {
		t.Fatal(err)
	}
	event("E3", "U0000ALX", "the deploy is failing, says someone linked", slackTS(3))
	waitFor(t, "the answer to someone linked", func() bool { return len(o.posts()) == 1 })

	bots(t, o.c, slack.BotsRequest{Op: "archive", Name: "Ops"})
	event("E4", "U0000ALX", "the deploy is failing, to an archived bot", slackTS(4))
	time.Sleep(300 * time.Millisecond)
	if len(o.posts()) != 1 {
		t.Fatalf("it answered %v, want nothing through an archived bot", o.posts())
	}
}

// A bot of an agent that is not a persistent one overhears nothing, so the org's Slack facts don't say bots
// hear channels when only such bots are in.
func TestASessionsBotIsNotSaidToOverhear(t *testing.T) {
	o, _, _, c, ext := slackOrgExt(t)
	ext.Relevant = func(context.Context, extensions.Listener, string) (bool, string, error) { return true, "", nil }
	if err := c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, c, slack.BotsRequest{Op: "create", Name: "Deployer", Agent: "cc-00000001"}).Bots[0]
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	var got string
	for _, f := range ext.Summary(context.Background(), "acme").Facts {
		if f.Label == "Channel Messages Nobody Tagged" {
			got = f.Value
		}
	}
	if got != "Not Heard (Auto Mode Off)" {
		t.Fatalf("console says channels are %q, want nothing heard: a session's bot overhears nothing", got)
	}
}

// heardLog keeps what the server logs of the channel messages agents heard and did not.
type heardLog struct {
	mu    sync.Mutex
	lines []string
}

func (h *heardLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *heardLog) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *heardLog) WithGroup(string) slog.Handler            { return h }
func (h *heardLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "slack channel messages heard and not" {
		return nil
	}
	line := r.Message
	r.Attrs(func(a slog.Attr) bool {
		line += " " + a.Key + "=" + a.Value.String()
		return true
	})
	h.mu.Lock()
	h.lines = append(h.lines, line)
	h.mu.Unlock()
	return nil
}

// reasons are the reasons logged so far, each once.
func (h *heardLog) reasons() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, l := range h.lines {
		for _, f := range strings.Fields(l) {
			k, _, ok := strings.Cut(f, "=")
			if ok && k != "org" && !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	slices.Sort(out)
	return out
}

// Every gate between a person's channel message and an agent's own bot drops what it drops without a word
// in Slack, as it should; the server counts why, by reason alone, so that an agent that never heard a
// message can be told apart from one that heard it and did not answer. The counts say nothing of the
// message, who sent it, where, or to which agent.
func TestWhyAnAgentsBotDidNotHearAMessageIsCountedByReasonAlone(t *testing.T) {
	log := &heardLog{}
	was := slog.Default()
	slog.SetDefault(slog.New(log))
	t.Cleanup(func() { slog.SetDefault(was) })
	o := newStaffed(t, true)
	o.ext.HeardEvery = time.Nanosecond // every count logged as it comes
	o.ext.Relevant = func(_ context.Context, _ extensions.Listener, text string) (bool, string, error) {
		if strings.Contains(text, "boom") {
			return false, "", fmt.Errorf("the model is down")
		}
		if !strings.Contains(text, "deploy") {
			return false, "social", nil
		}
		return true, "", nil
	}
	prompt := "You watch deploys."
	o.create(t, o.c, persistent.Settings{Name: "ops", Prompt: &prompt})
	app := o.ownBot(t, "ops")
	hear := func(id string, ev, env map[string]any) {
		t.Helper()
		full := map[string]any{"type": "event_callback", "team_id": "T1", "api_app_id": app, "event_id": id, "event": ev}
		for k, v := range env {
			full[k] = v
		}
		if code := o.botEventFrom(t, app, "own-signing", full); code != http.StatusOK {
			t.Fatalf("event %s: %d", id, code)
		}
	}
	msg := func(user, text, ts string) map[string]any {
		return map[string]any{"type": "message", "user": user, "text": text, "channel": "C0000DEP", "channel_type": "channel", "ts": ts}
	}
	want := []string{}
	expect := func(reason string) {
		t.Helper()
		want = append(want, "bot."+reason)
		slices.Sort(want)
		for end := time.Now().Add(5 * time.Second); !slices.Equal(log.reasons(), want); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("counted %v, want %v", log.reasons(), want)
			}
		}
	}
	hear("E1", msg("U0000ALX", "lunch?", slackTS(1)), nil)
	expect("social")
	hear("E1b", msg("U0000ALX", "&gt; the deploy is failing", slackTS(13)), nil)
	expect("quoted")
	hear("E2", msg("U0000ALX", "<@U0000BOB> the deploy is failing", slackTS(2)), nil)
	expect("mentions_someone")
	hear("E3", msg("U0000ALX", "the deploy failed an hour ago", fmt.Sprintf("%d.000000", time.Now().Add(-time.Hour).Unix())), nil)
	expect("stale")
	hear("E4", msg("U0000ALX", "the deploy is failing in Slack Connect", slackTS(4)), map[string]any{"is_ext_shared_channel": true})
	expect("slack_connect")
	hear("E5", msg("U0000ALX", "the deploy is failing in their workspace", slackTS(5)), map[string]any{"team_id": "T2"})
	expect("other_workspace")
	reply := msg("U0000ALX", "the deploy is failing, in a thread", slackTS(6))
	reply["thread_ts"] = slackTS(99)
	hear("E6", reply, nil)
	expect("thread_not_followed")
	joined := msg("U0000ALX", "<@U0000ALX> has joined the channel", slackTS(7))
	joined["subtype"] = "channel_join"
	hear("E7", joined, nil)
	expect("subtype")
	hear("E8", msg("U0000ALX", "boom, the deploy", slackTS(8)), nil)
	expect("relevance_error")
	hear("E9", msg("U0000ALX", "the deploy is failing", slackTS(9)), nil)
	expect("heard")
	waitFor(t, "the answer to what it heard", func() bool { return len(o.posts()) == 1 })

	if err := o.c.Post(context.Background(), "agents/edit", persistent.Settings{Name: "ops", Deny: []string{"read_slack"}}, nil); err != nil {
		t.Fatal(err)
	}
	hear("E10", msg("U0000ALX", "the deploy is failing still", slackTS(10)), nil)
	expect("no_listener")
	if err := o.c.Post(context.Background(), "agents/edit", persistent.Settings{Name: "ops", Allow: []string{"read_slack"}}, nil); err != nil {
		t.Fatal(err)
	}
	restrict(t, o.c)
	hear("E11", msg("U0000EVE", "the deploy is failing, says someone not linked", slackTS(11)), nil)
	expect("sender_not_linked")
	bots(t, o.c, slack.BotsRequest{Op: "archive", Name: "Ops"})
	hear("E12", msg("U0000ALX", "the deploy is failing, to an archived bot", slackTS(12)), nil)
	expect("bot_archived")

	log.mu.Lock()
	defer log.mu.Unlock()
	for _, l := range log.lines {
		for _, leak := range []string{"deploy", "lunch", "U0000", "C0000", app, "ops", "Ops", "You watch", "agent="} {
			if strings.Contains(l, leak) {
				t.Fatalf("logged %q, which holds %q: want reasons and counts alone", l, leak)
			}
		}
	}
}

// The counts are logged at most once a minute for each org, the first message after a quiet spell at once,
// so a busy channel does not log a line for every message.
func TestWhyAMessageWasNotHeardIsLoggedAtMostOnceAMinute(t *testing.T) {
	log := &heardLog{}
	was := slog.Default()
	slog.SetDefault(slog.New(log))
	t.Cleanup(func() { slog.SetDefault(was) })
	o := newStaffed(t, true)
	o.ext.Relevant = func(context.Context, extensions.Listener, string) (bool, string, error) { return false, "", nil }
	prompt := "You watch deploys."
	o.create(t, o.c, persistent.Settings{Name: "ops", Prompt: &prompt})
	app := o.ownBot(t, "ops")
	for i := 1; i <= 5; i++ {
		o.botEvent(t, app, "own-signing", fmt.Sprintf("E%d", i), map[string]any{"type": "message", "user": "U0000ALX", "text": "lunch?", "channel": "C0000DEP", "channel_type": "channel", "ts": slackTS(i)})
	}
	waitFor(t, "the first count logged", func() bool { return len(log.reasons()) == 1 })
	time.Sleep(300 * time.Millisecond)
	log.mu.Lock()
	defer log.mu.Unlock()
	if len(log.lines) != 1 || !strings.HasSuffix(log.lines[0], "org=acme bot.below_threshold=1") {
		t.Fatalf("logged %q, want one line, for the first message; the rest wait their minute", log.lines)
	}
}

// The model is told what people call an agent where it heard: its bot's name, when that is not the
// agent's own, so a message to the bot by name is not taken for one to someone else. Through the org's
// app there is no other name.
func TestTheModelKnowsTheNameOfTheBotThatOverheard(t *testing.T) {
	o := newStaffed(t, true)
	var mu sync.Mutex
	weighed := map[string]extensions.Listener{}
	o.ext.Relevant = func(_ context.Context, l extensions.Listener, text string) (bool, string, error) {
		mu.Lock()
		weighed[text] = l
		mu.Unlock()
		return false, "", nil
	}
	heard := func(text string) (extensions.Listener, bool) {
		mu.Lock()
		defer mu.Unlock()
		l, ok := weighed[text]
		return l, ok
	}
	prompt := "You watch deploys."
	o.create(t, o.c, persistent.Settings{Name: "ops", Prompt: &prompt})
	o.create(t, o.c, persistent.Settings{Name: "watch", Channels: []string{"C0000DEP"}, Prompt: &prompt})
	slackMode(t, o.c, slack.ModeAuto)
	if err := o.c.Post(context.Background(), "slack/setup", slack.SetupRequest{Refresh: "xoxe-refresh-1", Name: "Acme Agents"}, nil); err != nil {
		t.Fatal(err)
	}
	made := bots(t, o.c, slack.BotsRequest{Op: "create", Name: "Deploy Watcher", Persistent: "ops"}).Bots[0]
	u, _ := url.Parse(made.InstallURL)
	if code, page := get(t, o.srv.URL+"/v1/slack/oauth?code=c&state="+url.QueryEscape(u.Query().Get("state"))); code != http.StatusOK {
		t.Fatalf("install %d: %s", code, page)
	}
	o.botEvent(t, made.AppID, "own-signing", "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "deploy watcher, is the rollout done", "channel": "C0000DEP", "channel_type": "channel", "ts": slackTS(1)})
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "is the deploy done", "channel": "C0000DEP", "channel_type": "channel", "ts": slackTS(2)})
	waitFor(t, "both messages weighed", func() bool {
		_, a := heard("deploy watcher, is the rollout done")
		_, b := heard("is the deploy done")
		return a && b
	})
	if l, _ := heard("deploy watcher, is the rollout done"); l.Name != "ops" || l.Handle != "Deploy Watcher" {
		t.Fatalf("weighed for %+v, want ops, called Deploy Watcher by its bot", l)
	}
	if l, _ := heard("is the deploy done"); l.Name != "watch" || l.Handle != "" {
		t.Fatalf("weighed for %+v through the org's app, want watch, with no other name", l)
	}
}

// Beside the org's app, an agent reads a channel its bot is in through the bot, which is the one in it:
// one it was given as well as one it was not, and a private one only the bot can find by name.
func TestAnAgentReadsWhereItsBotWasInvitedThroughTheBot(t *testing.T) {
	o := newStaffed(t, true)
	ops := o.create(t, o.c, persistent.Settings{Name: "ops", Channels: []string{persistent.All}})
	o.ownBot(t, "ops")
	o.slack.mu.Lock()
	o.slack.invited = []string{"C0000DEP", "G0000WAR"}
	o.slack.mu.Unlock()
	read := func(target string, n int) {
		t.Helper()
		if _, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: ops}, Text: "read " + target}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "reading "+target, func() bool { return len(o.slack.called("conversations.history")) == n })
		if a := o.slack.auths("conversations.history"); a[n-1] != "Bearer xoxb-own" {
			t.Fatalf("read %s with %s, want its own bot", target, a[n-1])
		}
	}
	read("C0000DEP", 1)
	read("#war-room", 2)
	if c := o.slack.called("conversations.history"); c[1]["channel"] != "G0000WAR" {
		t.Fatalf("read %v, want the private channel", c[1])
	}
	// A channel the bot is not in, it reads through the org's app, as it was given every channel.
	o.slack.mu.Lock()
	o.slack.invited = nil
	o.slack.mu.Unlock()
	if _, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: ops}, Text: "read C0000DEP"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reading C0000DEP again", func() bool { return len(o.slack.called("conversations.history")) == 3 })
	if a := o.slack.auths("conversations.history"); a[2] != "Bearer xoxb-secret" {
		t.Fatalf("read with %s, want the org's app", a[2])
	}
}
