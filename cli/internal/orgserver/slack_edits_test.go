package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// editedAt is when the edits here were made, as Slack says it.
const editedAt = "1700000900.000000"

// edit is the event Slack sends when a person edits what a message says: the message as it is and as it
// was, in an event of its own with no user. thread is the thread the message is in, or "" for none.
func edit(user, was, now, channel, kind, ts, thread string) map[string]any {
	msg := func(text string) map[string]any {
		m := map[string]any{"type": "message", "user": user, "text": text, "ts": ts}
		if thread != "" {
			m["thread_ts"] = thread
		}
		return m
	}
	is := msg(now)
	is["edited"] = map[string]any{"user": user, "ts": editedAt}
	return map[string]any{"type": "message", "subtype": "message_changed", "hidden": true, "channel": channel, "channel_type": kind,
		"ts": "1700000901.000000", "message": is, "previous_message": msg(was)}
}

// with changes the message an edit event says there is now.
func with(ev map[string]any, change func(now map[string]any)) map[string]any {
	change(ev["message"].(map[string]any))
	return ev
}

// quiet fails when anything more reaches the laptop's agent, or is said or marked on Slack, than had.
func quiet(t *testing.T, fs *fakeSlack, laptop *fakeMachine, what string) func() {
	t.Helper()
	sent, posts, marks := laptop.sentCount(), len(fs.called("chat.postMessage")), len(fs.called("reactions.add"))
	return func() {
		t.Helper()
		time.Sleep(300 * time.Millisecond)
		if n := laptop.sentCount(); n != sent {
			laptop.mu.Lock()
			defer laptop.mu.Unlock()
			t.Fatalf("%s reached the agent: %q", what, laptop.sent[n-1].Text)
		}
		if got := fs.called("chat.postMessage"); len(got) != posts {
			t.Fatalf("%s had %v said on Slack, want nothing", what, got[len(got)-1])
		}
		if got := fs.called("reactions.add"); len(got) != marks {
			t.Fatalf("%s was marked %v, want no mark", what, got[len(got)-1])
		}
	}
}

// A person who edits what they said in a DM with an agent has the agent told once: what the message says
// now, that it is an edit of the one it was given, and what that said. Nothing is said or marked on Slack.
func TestAnEditedDMReachesItsAgentOnceAsAnEdit(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	if _, err := c.Send(context.Background(), pool.SendRequest{Slack: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000020.000000"})
	waitFor(t, "the DM to reach the agent", func() bool { return laptop.sentCount() == 1 })
	waitFor(t, "the DM to be marked", func() bool { return len(fs.called("reactions.add")) == 1 })
	posts := len(fs.called("chat.postMessage"))

	// Slack retries the event, and tells of the same edit again in another.
	ev := edit("U0000ALX", "us-east", "us-west, sorry", "D0000ALX", "im", "1700000020.000000", "")
	for _, id := range []string{"E2", "E2", "E3"} {
		if code := o.slackEvent(t, id, ev); code != http.StatusOK {
			t.Fatalf("event status %d", code)
		}
	}
	waitFor(t, "the edit to reach the agent", func() bool { return laptop.sentCount() == 2 })
	time.Sleep(300 * time.Millisecond)
	laptop.mu.Lock()
	if len(laptop.sent) != 2 {
		t.Fatalf("agent got %d messages, want the DM and its edit once", len(laptop.sent))
	}
	got := laptop.sent[1]
	laptop.mu.Unlock()
	for _, want := range []string{"in a DM, edited", "already given (ts 1700000020.000000)", "not a new one", "Before the edit it said:\n> us-east\nIt now says:\n\nus-west, sorry",
		`cdrop reply slack:D0000ALX "..."`} {
		if !strings.Contains(got.Text, want) {
			t.Fatalf("agent got %q, want it to say %q", got.Text, want)
		}
	}
	if got.ID != "cc-00000001" || got.From != "Alex on Slack" {
		t.Fatalf("agent got %+v", got)
	}
	if n := len(fs.called("chat.postMessage")); n != posts {
		t.Fatalf("%d more messages on Slack after the edit, want none", n-posts)
	}
	if n := len(fs.called("reactions.add")); n != 1 {
		t.Fatalf("%d marks, want only the one on the DM as it was first said", n)
	}

	// A second edit of the same message is another edit.
	again := with(edit("U0000ALX", "us-west, sorry", "eu-west", "D0000ALX", "im", "1700000020.000000", ""), func(now map[string]any) {
		now["edited"] = map[string]any{"user": "U0000ALX", "ts": "1700000950.000000"}
	})
	o.slackEvent(t, "E4", again)
	waitFor(t, "the second edit to reach the agent", func() bool { return laptop.sentCount() == 3 })

	// The files a message came with are not told of again as files the agent can't open.
	o.slackEvent(t, "E5", with(edit("U0000ALX", "see the chart", "see the chart of p99", "D0000ALX", "im", "1700000021.000000", ""), func(now map[string]any) {
		now["subtype"], now["files"] = "file_share", []any{shot("F1", "chart.png", "image/png", 10)}
	}))
	waitFor(t, "the edit of a message with a file to reach the agent", func() bool { return laptop.sentCount() == 4 })
	laptop.mu.Lock()
	defer laptop.mu.Unlock()
	if got := laptop.sent[3].Text; !strings.Contains(got, "The files it came with are as they were.") || strings.Contains(got, "can't open") {
		t.Fatalf("agent got %q, want the files said to be as they were", got)
	}
}

// An edit that reaches no agent, its agent being away, is not taken for handed over: Slack's next telling
// of it reaches the agent once it is back.
func TestAnEditThatReachedNoAgentIsHandedOverWhenSlackTellsOfItAgain(t *testing.T) {
	o, _, laptop, c := slackOrg(t)
	if _, err := c.Send(context.Background(), pool.SendRequest{Slack: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	laptop.mu.Lock()
	was := laptop.agents
	laptop.agents = nil
	laptop.mu.Unlock()
	waitFor(t, "the agent to be gone", func() bool { return len(o.server.agents("acme")) == 0 })
	ev := edit("U0000ALX", "us-east", "us-west", "D0000ALX", "im", "1700000020.000000", "")
	o.slackEvent(t, "E1", ev)
	time.Sleep(300 * time.Millisecond)
	laptop.mu.Lock()
	laptop.agents = was
	laptop.mu.Unlock()
	waitFor(t, "the agent to be back", func() bool { return len(o.server.agents("acme")) == 1 })
	if n := laptop.sentCount(); n != 0 {
		t.Fatalf("the agent got %d messages while it was away", n)
	}
	o.slackEvent(t, "E2", ev)
	waitFor(t, "the edit to reach the agent", func() bool { return laptop.sentCount() == 1 })
}

// A person's edit in a thread is the person speaking there: agents that had stopped hearing each other,
// three of their messages in a row gone by, hear each other again.
func TestAnEditInAThreadLetsItsAgentsHearEachOtherAgain(t *testing.T) {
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
	ts := strings.TrimPrefix(thread, "slack:C0000DEP/")
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "wait for QA", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000011.000000", "thread_ts": ts})
	waitFor(t, "the reply to reach the agent", func() bool { return len(laptop.heard("cc-00000001", "wait for QA")) == 1 })
	post := func(agent, text string) {
		t.Helper()
		if _, err := c.Send(ctx, pool.SendRequest{Slack: thread, Text: text, Agent: agent}); err != nil {
			t.Fatal(err)
		}
	}
	other := map[string]string{"cc-00000001": "cc-00000002", "cc-00000002": "cc-00000001"}
	for i, agent := range []string{"cc-00000002", "cc-00000001", "cc-00000002"} {
		text := "relay " + string(rune('1'+i))
		post(agent, text)
		waitFor(t, "the other agent to hear "+text, func() bool { return len(laptop.heard(other[agent], text)) == 1 })
	}
	post("cc-00000001", "relay 4")
	time.Sleep(300 * time.Millisecond)
	if got := laptop.heard("cc-00000002", "relay 4"); len(got) != 0 {
		t.Fatalf("the fourth agent message in a row was handed on: %v", got)
	}
	o.slackEvent(t, "E2", edit("U0000ALX", "wait for QA", "wait for QA and the freeze", "C0000DEP", "channel", "1700000011.000000", ts))
	for _, agent := range []string{"cc-00000001", "cc-00000002"} {
		waitFor(t, agent+" to hear the edit", func() bool { return len(laptop.heard(agent, "and the freeze")) == 1 })
	}
	post("cc-00000002", "relay 5")
	waitFor(t, "the agents to hear each other again", func() bool { return len(laptop.heard("cc-00000001", "relay 5")) == 1 })
}

// With a front agent the DM is the front's: an edit there goes to it, told as the message was which agent
// may be waiting on the answer.
func TestAnEditedDMToTheAppGoesToThePersistentAgentToldWhoMayBeWaiting(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	if _, err := o.c.Send(context.Background(), pool.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	// The front agent has not answered in the DM since, which would make the DM its own.
	o.slackEvent(t, "E1", edit("U0000ALX", "actually eu-west", "actually eu-central", "D0000ALX", "im", "1700000042.000000", ""))
	got := said(t, o.c, front, "actually eu-central")
	for _, want := range []string{"already given (ts 1700000042.000000)", "Agent laptop/cc-00000001 last messaged this person", "> actually eu-west\nIt now says:\n\nactually eu-central"} {
		if !strings.Contains(got, want) {
			t.Fatalf("the persistent agent was told %q, want it to say %q", got, want)
		}
	}
	if o.laptop.sentCount() != 0 {
		t.Fatal("the edit reached the agent on a machine as well")
	}
}

// An edit of a reply in a thread an agent is in reaches every agent there, with the thread to answer in.
func TestAnEditedReplyInAThreadAnAgentIsInReachesIt(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	out, err := c.Send(context.Background(), pool.SendRequest{Slack: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	thread := out.Results[0].ID
	ts := strings.TrimPrefix(thread, "slack:C0000DEP/")
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "yes, ship it", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000011.000000", "thread_ts": ts})
	waitFor(t, "the reply to reach the agent", func() bool { return laptop.sentCount() == 1 })
	waitFor(t, "the reply to be marked", func() bool { return len(fs.called("reactions.add")) == 1 })

	o.slackEvent(t, "E2", edit("U0000ALX", "yes, ship it", "yes, ship it\nafter the freeze", "C0000DEP", "channel", "1700000011.000000", ts))
	waitFor(t, "the edit to reach the agent", func() bool { return laptop.sentCount() == 2 })
	laptop.mu.Lock()
	got := laptop.sent[1].Text
	laptop.mu.Unlock()
	for _, want := range []string{"in a thread in <#C0000DEP>, edited", "(ts 1700000011.000000)", "> yes, ship it\nIt now says:\n\nyes, ship it\nafter the freeze", "cdrop reply " + thread + ` "..."`} {
		if !strings.Contains(got, want) {
			t.Fatalf("agent got %q, want it to say %q", got, want)
		}
	}
}

// An edit wakes nobody where the message did not: at the top of a channel, in a thread no agent is in, or
// said to the app in an org with no agent to take it.
func TestAnEditWhereNoAgentWasGivenTheMessageIsIgnored(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	if _, err := c.Send(context.Background(), pool.SendRequest{Slack: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	check := quiet(t, fs, laptop, "an edit no agent was given the message of")
	o.slackEvent(t, "E1", edit("U0000ALX", "lunch?", "lunch at noon?", "C0000DEP", "channel", "1700000040.000000", ""))
	o.slackEvent(t, "E2", edit("U0000ALX", "ok", "ok then", "C0000DEP", "channel", "1700000042.000000", "1700000041.000000"))
	o.slackEvent(t, "E3", edit("U0000ALX", "<@U0000BOT> hello", "<@U0000BOT> hello there", "C0000DEP", "channel", "1700000043.000000", ""))
	// Nor in a DM no agent opened.
	o.slackEvent(t, "E4", edit("U0000ALX", "hi", "hi!", "D0000ALX", "im", "1700000044.000000", ""))
	check()
}

// Slack says a message changed for more than a person's edit of its text: a link unfurled, an app updated
// its own message, the app's own user, a message with nothing said before. None reaches an agent.
func TestAChangeThatIsNotAPersonsEditOfTheTextIsIgnored(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	if _, err := c.Send(context.Background(), pool.SendRequest{Slack: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	dm := func(was, now string) map[string]any {
		return edit("U0000ALX", was, now, "D0000ALX", "im", "1700000020.000000", "")
	}
	check := quiet(t, fs, laptop, "a change that is not a person's edit")
	// The text is as it was: Slack unfurled a link in it.
	o.slackEvent(t, "E1", with(dm("see https://example.com", "see https://example.com"), func(now map[string]any) {
		now["attachments"] = []any{map[string]any{"title": "Example"}}
	}))
	// A bot's message, updated by the bot.
	o.slackEvent(t, "E2", with(dm("working", "done"), func(now map[string]any) { now["bot_id"] = "B0000OTH" }))
	o.slackEvent(t, "E3", with(dm("working", "done"), func(now map[string]any) { now["subtype"] = "bot_message" }))
	// The app's own message.
	o.slackEvent(t, "E4", edit("U0000BOT", "working", "done", "D0000ALX", "im", "1700000021.000000", ""))
	// Changed, but not edited by anyone, or not by whoever said it.
	o.slackEvent(t, "E5", with(dm("one", "two"), func(now map[string]any) { delete(now, "edited") }))
	o.slackEvent(t, "E6", with(dm("one", "two"), func(now map[string]any) { now["edited"] = map[string]any{"user": "U0000BOB", "ts": editedAt} }))
	// Nothing to compare it with.
	gone := dm("one", "two")
	delete(gone, "previous_message")
	o.slackEvent(t, "E7", gone)
	// A message deleted, which is not an edit at all.
	o.slackEvent(t, "E8", map[string]any{"type": "message", "subtype": "message_deleted", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000902.000000",
		"deleted_ts": "1700000020.000000", "previous_message": map[string]any{"type": "message", "user": "U0000ALX", "text": "one", "ts": "1700000020.000000"}})
	check()

	// The same person's edit of the text does.
	o.slackEvent(t, "E9", dm("one", "two"))
	waitFor(t, "a person's edit to reach the agent", func() bool { return laptop.sentCount() == 1 })
}

// Someone whose messages may not reach the org's agents does not reach them by editing one, and is told
// nothing: a person not linked to an org that takes only linked people, and, in an org open to its
// workspace, a person of another workspace or anyone in a channel shared with another organization.
func TestAnEditByAPersonWhoMayNotReachAgentsIsIgnored(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	ctx := context.Background()
	out, err := c.Send(ctx, pool.SendRequest{Slack: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:C0000DEP/")
	reply := func(user string) map[string]any {
		return edit(user, "no", "yes", "C0000DEP", "channel", "1700000011.000000", ts)
	}
	shared := func(id string, ev map[string]any) {
		t.Helper()
		o.slackEnvelope(t, map[string]any{"type": "event_callback", "team_id": "T1", "event_id": id, "is_ext_shared_channel": true, "event": ev})
	}

	check := quiet(t, fs, laptop, "an edit by someone outside the workspace")
	shared("E1", reply("U0000BOB"))
	o.slackEvent(t, "E2", with(reply("U0000BOB"), func(now map[string]any) { now["user_team"] = "T2" }))
	check()

	restrict(t, c)
	if err := c.Post(ctx, "slack/members", map[string]string{"op": "add", "user": "@alex"}, nil); err != nil {
		t.Fatal(err)
	}
	check = quiet(t, fs, laptop, "an edit by someone not linked")
	o.slackEvent(t, "E3", reply("U0000BOB"))
	check()

	// A linked person's edit reaches the agent, in a shared channel too.
	shared("E4", reply("U0000ALX"))
	waitFor(t, "a linked person's edit to reach the agent", func() bool { return laptop.sentCount() == 1 })
}

// slackEnvelope sends a whole envelope as the shared app, as slackEvent sends an event.
func (o *org) slackEnvelope(t *testing.T, env map[string]any) {
	t.Helper()
	body, _ := json.Marshal(env)
	req, _ := http.NewRequest("POST", o.srv.URL+"/v1/slack/events", bytes.NewReader(body))
	for k, v := range slack.Sign("signing", body, time.Now()) {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("event status %d", resp.StatusCode)
	}
}

// An agent's own bot takes it the edit of what the bot took it: a DM, a mention, a reply in the thread
// under one, and what the agent overheard. An edit of anything else in the channel is ignored, and Slack's
// second telling of an edited mention is not a second mention.
func TestABotTakesItsAgentTheEditsOfWhatItTookIt(t *testing.T) {
	o := newStaffed(t, false)
	o.ext.Relevant = func(_ context.Context, _ extensions.Listener, text string) (bool, string, error) {
		return strings.Contains(text, "deploy"), "", nil
	}
	prompt := "You watch deploys."
	ops := o.create(t, o.c, persistent.Settings{Name: "ops", Prompt: &prompt})
	app := o.ownBot(t, "ops")
	n := 0
	send := func(ev map[string]any) {
		t.Helper()
		n++
		if code := o.botEvent(t, app, "own-signing", "E"+string(rune('a'+n)), ev); code != http.StatusOK {
			t.Fatalf("event %d: %d", n, code)
		}
	}
	answers := func(want int, text string) map[string]any {
		t.Helper()
		waitFor(t, "the answer to "+text, func() bool { return len(o.posts()) >= want })
		time.Sleep(300 * time.Millisecond)
		posts := o.posts()
		if len(posts) != want || posts[want-1]["text"] != "you said: "+text {
			t.Fatalf("it posted %v, want %d answers, the last to %q", posts, want, text)
		}
		return posts[want-1]
	}
	told := func(marker string, wants ...string) {
		t.Helper()
		got := said(t, o.c, ops, marker)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Fatalf("it was told %q, want it to say %q", got, want)
			}
		}
	}

	// A DM, edited: answered at the top of the DM, as the DM was.
	send(map[string]any{"type": "message", "user": "U0000ALX", "text": "restart the worker", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000070.000000"})
	answers(1, "restart the worker")
	send(edit("U0000ALX", "restart the worker", "restart the web server", "D0000ALX", "im", "1700000070.000000", ""))
	if got := answers(2, "restart the web server"); got["channel"] != "D0000ALX" || got["thread_ts"] != nil {
		t.Fatalf("it answered an edited DM with %v, want an answer at the top of the DM", got)
	}
	told("restart the web server", "in a DM.\nchannel: D0000ALX\nts: 1700000070.000000\n", "already given (ts 1700000070.000000)",
		"Before the edit it said:\n> restart the worker\nIt now says:\n\nrestart the web server")

	// A mention, edited. Slack tells of it as a message that changed and as a mention again: one edit.
	mention := map[string]any{"type": "app_mention", "user": "U0000ALX", "text": "<@U0000BOT> status of staging?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000072.000000"}
	send(mention)
	answers(3, "@Ops status of staging?")
	again := maps.Clone(mention)
	again["text"], again["edited"] = "<@U0000BOT> status of prod?", map[string]any{"user": "U0000ALX", "ts": editedAt}
	send(again)
	send(edit("U0000ALX", "<@U0000BOT> status of staging?", "<@U0000BOT> status of prod?", "C0000DEP", "channel", "1700000072.000000", ""))
	send(again)
	if got := answers(4, "@Ops status of prod?"); got["thread_ts"] != "1700000072.000000" {
		t.Fatalf("it answered an edited mention with %v, want it in the thread under the mention", got)
	}
	told("@Ops status of prod?", "> @Ops status of staging?\nIt now says:", "thread: 1700000072.000000")

	// A reply in that thread, edited.
	send(map[string]any{"type": "message", "user": "U0000ALX", "text": "and the queue?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000073.000000", "thread_ts": "1700000072.000000"})
	answers(5, "and the queue?")
	send(edit("U0000ALX", "and the queue?", "and the job queue?", "C0000DEP", "channel", "1700000073.000000", "1700000072.000000"))
	answers(6, "and the job queue?")

	// What nobody tagged anyone in: the agent overheard one, and is told of that one's edit alone.
	ts, lunch, other, under := slackTS(1), slackTS(2), slackTS(3), slackTS(4)
	send(map[string]any{"type": "message", "user": "U0000ALX", "text": "lunch?", "channel": "C0000DEP", "channel_type": "channel", "ts": lunch})
	send(map[string]any{"type": "message", "user": "U0000ALX", "text": "the deploy is failing", "channel": "C0000DEP", "channel_type": "channel", "ts": ts})
	answers(7, "the deploy is failing")
	send(edit("U0000ALX", "lunch?", "lunch after the deploy?", "C0000DEP", "channel", lunch, ""))
	send(edit("U0000ALX", "ok", "ok, deploy", "C0000DEP", "channel", under, other)) // a thread it is not in
	send(edit("U0000ALX", "the deploy is failing", "the deploy to prod is failing", "C0000DEP", "channel", ts, ""))
	if got := answers(8, "the deploy to prod is failing"); got["thread_ts"] != ts {
		t.Fatalf("it answered an edit of what it overheard with %v, want it in the thread under the message", got)
	}

	// A mention edited into a message the bot never took to its agent is a mention, heard once.
	late := map[string]any{"type": "app_mention", "user": "U0000ALX", "text": "<@U0000BOT> lunch after the deploy?", "channel": "C0000DEP", "channel_type": "channel",
		"ts": lunch, "edited": map[string]any{"user": "U0000ALX", "ts": "1700000960.000000"}}
	send(late)
	answers(9, "@Ops lunch after the deploy?")
	send(with(edit("U0000ALX", "lunch after the deploy?", "<@U0000BOT> lunch after the deploy?", "C0000DEP", "channel", lunch, ""), func(now map[string]any) {
		now["edited"] = map[string]any{"user": "U0000ALX", "ts": "1700000960.000000"}
	}))
	answers(9, "@Ops lunch after the deploy?")
}
