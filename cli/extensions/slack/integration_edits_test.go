package slack_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/hires"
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

// say sends a person's message as the org's app hears it, and waits until n messages have reached the
// laptop's agents.
func say(t *testing.T, o *org, laptop *fakeMachine, id, user, text, channel, kind, ts, thread string, n int) {
	t.Helper()
	ev := map[string]any{"type": "message", "user": user, "text": text, "channel": channel, "channel_type": kind, "ts": ts}
	if thread != "" {
		ev["thread_ts"] = thread
	}
	o.slackEvent(t, id, ev)
	waitFor(t, "the message "+text, func() bool { return laptop.SentCount() == n })
}

// quiet fails when anything more reaches the laptop's agent, or is said or marked on Slack, than had.
func quiet(t *testing.T, fs *fakeSlack, laptop *fakeMachine, what string) func() {
	t.Helper()
	sent, posts, marks := laptop.SentCount(), len(fs.called("chat.postMessage")), len(fs.called("reactions.add"))
	return func() {
		t.Helper()
		time.Sleep(300 * time.Millisecond)
		if n := laptop.SentCount(); n != sent {
			laptop.Mu.Lock()
			defer laptop.Mu.Unlock()
			t.Fatalf("%s reached the agent: %q", what, laptop.Sent[n-1].Text)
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
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000020.000000"})
	waitFor(t, "the DM to reach the agent", func() bool { return laptop.SentCount() == 1 })
	waitFor(t, "the DM to be marked", func() bool { return len(fs.called("reactions.add")) == 1 })
	posts := len(fs.called("chat.postMessage"))

	// Slack retries the event.
	ev := edit("U0000ALX", "us-east", "us-west, sorry", "D0000ALX", "im", "1700000020.000000", "")
	for range 2 {
		if code := o.slackEvent(t, "E2", ev); code != http.StatusOK {
			t.Fatalf("event status %d", code)
		}
	}
	waitFor(t, "the edit to reach the agent", func() bool { return laptop.SentCount() == 2 })
	time.Sleep(300 * time.Millisecond)
	laptop.Mu.Lock()
	if len(laptop.Sent) != 2 {
		t.Fatalf("agent got %d messages, want the DM and its edit once", len(laptop.Sent))
	}
	got := laptop.Sent[1]
	laptop.Mu.Unlock()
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
	waitFor(t, "the second edit to reach the agent", func() bool { return laptop.SentCount() == 3 })

	// The files a message came with are not told of again as files the agent can't open.
	o.slackEvent(t, "E6", map[string]any{"type": "message", "subtype": "file_share", "user": "U0000ALX", "text": "see the chart", "channel": "D0000ALX", "channel_type": "im",
		"ts": "1700000021.000000", "files": []any{shot("F1", "chart.png", "image/png", 10)}})
	waitFor(t, "the message with a file to reach the agent", func() bool { return laptop.SentCount() == 4 })
	o.slackEvent(t, "E5", with(edit("U0000ALX", "see the chart", "see the chart of p99", "D0000ALX", "im", "1700000021.000000", ""), func(now map[string]any) {
		now["subtype"], now["files"] = "file_share", []any{shot("F1", "chart.png", "image/png", 10)}
	}))
	waitFor(t, "the edit of a message with a file to reach the agent", func() bool { return laptop.SentCount() == 5 })
	laptop.Mu.Lock()
	defer laptop.Mu.Unlock()
	if got := laptop.Sent[4].Text; !strings.Contains(got, "The files it came with are as they were.") || strings.Contains(got, "can't open") {
		t.Fatalf("agent got %q, want the files said to be as they were", got)
	}
}

// A person's edit in a thread is the person speaking there: agents that had stopped hearing each other,
// three of their messages in a row gone by, hear each other again.
func TestAnEditInAThreadLetsItsAgentsHearEachOtherAgain(t *testing.T) {
	o, _, laptop, c := slackOrg(t)
	ctx := context.Background()
	laptop.Mu.Lock()
	laptop.AgentList = append(laptop.AgentList, agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z"))
	laptop.Mu.Unlock()
	waitFor(t, "the second agent", func() bool { return len(o.Server.Agents("acme")) == 2 })
	out, err := c.Send(ctx, pool.SendRequest{To: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	thread := out.Results[0].ID
	ts := strings.TrimPrefix(thread, "slack:C0000DEP/")
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "wait for QA", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000011.000000", "thread_ts": ts})
	waitFor(t, "the reply to reach the agent", func() bool { return len(laptop.Heard("cc-00000001", "wait for QA")) == 1 })
	post := func(agent, text string) {
		t.Helper()
		if _, err := c.Send(ctx, pool.SendRequest{To: thread, Text: text, Agent: agent}); err != nil {
			t.Fatal(err)
		}
	}
	other := map[string]string{"cc-00000001": "cc-00000002", "cc-00000002": "cc-00000001"}
	for i, agent := range []string{"cc-00000002", "cc-00000001", "cc-00000002"} {
		text := "relay " + string(rune('1'+i))
		post(agent, text)
		waitFor(t, "the other agent to hear "+text, func() bool { return len(laptop.Heard(other[agent], text)) == 1 })
	}
	post("cc-00000001", "relay 4")
	time.Sleep(300 * time.Millisecond)
	if got := laptop.Heard("cc-00000002", "relay 4"); len(got) != 0 {
		t.Fatalf("the fourth agent message in a row was handed on: %v", got)
	}
	o.slackEvent(t, "E2", edit("U0000ALX", "wait for QA", "wait for QA and the freeze", "C0000DEP", "channel", "1700000011.000000", ts))
	waitFor(t, "the agent given the message to hear the edit", func() bool { return len(laptop.Heard("cc-00000001", "and the freeze")) == 1 })
	post("cc-00000002", "relay 5")
	waitFor(t, "the agents to hear each other again", func() bool { return len(laptop.Heard("cc-00000001", "relay 5")) == 1 })
	if got := laptop.Heard("cc-00000002", "and the freeze"); len(got) != 0 {
		t.Fatalf("the agent that joined after the message was told of its edit: %v", got)
	}
}

// With a front agent the DM is the front's: an edit there goes to it, told as a message would be which agent
// may be waiting on the answer.
func TestAnEditedDMToTheAppGoesToTheHireToldWhoMayBeWaiting(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	o.dm(t, "E1", "actually eu-west", "1700000042.000000")
	waitFor(t, "the hire's answer", func() bool { return len(o.posts()) == 1 })
	if _, err := o.c.Send(context.Background(), pool.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	o.slackEvent(t, "E2", edit("U0000ALX", "actually eu-west", "actually eu-central", "D0000ALX", "im", "1700000042.000000", ""))
	got := said(t, o.c, front, "actually eu-central")
	for _, want := range []string{"already given (ts 1700000042.000000)", "Agent laptop/cc-00000001 last messaged this person", "> actually eu-west\nIt now says:\n\nactually eu-central"} {
		if !strings.Contains(got, want) {
			t.Fatalf("the hire was told %q, want it to say %q", got, want)
		}
	}
	if o.laptop.SentCount() != 0 {
		t.Fatal("the edit reached the agent on a machine as well")
	}
}

// An edit is from the person who made it, as the message was, so a hire's turn on one is theirs.
func TestAnEditIsFromThePersonWhoLinkedTheAccount(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	o.dm(t, "E1", "who is there?", "1700000950.000000")
	waitFor(t, "the hire's answer", func() bool { return len(o.posts()) == 1 })
	o.slackEvent(t, "E2", edit("U0000ALX", "who is there?", "call list_machines {}", "D0000ALX", "im", "1700000950.000000", ""))
	if got := said(t, o.c, ops, "tool list_machines: "); !strings.Contains(got, "laptop: owned by Ada, who you are working for now") {
		t.Fatalf("for an edit by Alex, linked from Ada's laptop, list_machines said %q", got)
	}
}

// What a hire overheard through the org's app, in a channel it was given, was given to it too: it hears of
// an edit of that, and of no edit of what it did not hear.
func TestAnEditOfWhatAHireOverheardThroughTheAppReachesIt(t *testing.T) {
	o := staffedOrg(t)
	o.ext.Relevant = func(_ context.Context, _ extensionapi.Listener, text string) (bool, string, error) {
		return strings.Contains(text, "deploy"), "", nil
	}
	if err := o.c.Post(context.Background(), "slack/mode", map[string]string{"mode": slack.ModeAuto}, nil); err != nil {
		t.Fatal(err)
	}
	prompt := "You watch deploys."
	watch := o.create(t, o.c, hires.Settings{Name: "watch", Channels: []string{hires.All}, Prompt: &prompt})
	// Not just said, so an edit of it does not wait for it to turn up.
	ts, lunch := slackTS(1), fmt.Sprintf("%d.000000", time.Now().Add(-5*time.Minute).Unix())
	for id, m := range map[string][2]string{"E1": {"the deploy is failing", ts}, "E2": {"lunch?", lunch}} {
		o.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000ALX", "text": m[0], "channel": "C0000DEP", "channel_type": "channel", "ts": m[1]})
	}
	waitFor(t, "the answer to what it overheard", func() bool { return len(o.posts()) == 1 })
	o.slackEvent(t, "E3", edit("U0000ALX", "lunch?", "lunch after the deploy?", "C0000DEP", "channel", lunch, ""))
	o.slackEvent(t, "E4", edit("U0000ALX", "the deploy is failing", "the deploy to prod is failing", "C0000DEP", "channel", ts, ""))
	if got := said(t, o.c, watch, "the deploy to prod is failing"); !strings.Contains(got, "already given (ts "+ts+")") {
		t.Fatalf("it was told %q, want the edit of what it overheard", got)
	}
	time.Sleep(300 * time.Millisecond)
	if got := o.posts(); len(got) != 2 || got[1]["thread_ts"] != ts {
		t.Fatalf("it posted %v, want an answer to the message and to its edit alone", got)
	}
}

// An edit of a reply in a thread an agent is in reaches every agent there, with the thread to answer in.
func TestAnEditedReplyInAThreadAnAgentIsInReachesIt(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	out, err := c.Send(context.Background(), pool.SendRequest{To: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	thread := out.Results[0].ID
	ts := strings.TrimPrefix(thread, "slack:C0000DEP/")
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "yes, ship it", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000011.000000", "thread_ts": ts})
	waitFor(t, "the reply to reach the agent", func() bool { return laptop.SentCount() == 1 })
	waitFor(t, "the reply to be marked", func() bool { return len(fs.called("reactions.add")) == 1 })

	o.slackEvent(t, "E2", edit("U0000ALX", "yes, ship it", "yes, ship it\nafter the freeze", "C0000DEP", "channel", "1700000011.000000", ts))
	waitFor(t, "the edit to reach the agent", func() bool { return laptop.SentCount() == 2 })
	laptop.Mu.Lock()
	got := laptop.Sent[1].Text
	laptop.Mu.Unlock()
	for _, want := range []string{"in a thread in <#C0000DEP>, edited", "(ts 1700000011.000000)", "> yes, ship it\nIt now says:\n\nyes, ship it\nafter the freeze", "cdrop reply " + thread + ` "..."`} {
		if !strings.Contains(got, want) {
			t.Fatalf("agent got %q, want it to say %q", got, want)
		}
	}
}

// An edit wakes nobody where the message did not: at the top of a channel, in a thread no agent is in, said
// to the app in an org with no agent to take it, or in a DM no agent opened.
func TestAnEditWhereNoAgentWasGivenTheMessageIsIgnored(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	check := quiet(t, fs, laptop, "an edit no agent was given the message of")
	o.slackEvent(t, "E1", edit("U0000ALX", "lunch?", "lunch at noon?", "C0000DEP", "channel", "1700000040.000000", ""))
	o.slackEvent(t, "E2", edit("U0000ALX", "ok", "ok then", "C0000DEP", "channel", "1700000042.000000", "1700000041.000000"))
	o.slackEvent(t, "E3", edit("U0000ALX", "<@U0000BOT> hello", "<@U0000BOT> hello there", "C0000DEP", "channel", "1700000043.000000", ""))
	o.slackEvent(t, "E4", edit("U0000ALX", "hi", "hi!", "D0000ALX", "im", "1700000044.000000", ""))
	check()
}

// An edit goes to the agents the message was given to, not to those in the conversation by the time of the
// edit: an agent that joined the thread later, or opened the DM later, never had the message.
func TestAnEditGoesToWhoWasGivenTheMessageNotToWhoIsThereNow(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	ctx := context.Background()
	laptop.Mu.Lock()
	laptop.AgentList = append(laptop.AgentList, agent("laptop", "cc-00000002", "/work/app", "main", "", "2026-11-17T10:00:00Z"))
	laptop.Mu.Unlock()
	waitFor(t, "the second agent", func() bool { return len(o.Server.Agents("acme")) == 2 })
	send := func(to, text, agent string) string {
		t.Helper()
		out, err := c.Send(ctx, pool.SendRequest{To: to, Text: text, Agent: agent})
		if err != nil {
			t.Fatal(err)
		}
		return out.Results[0].ID
	}

	// The top of the thread and the first reply came before either agent; the second reply before the second.
	const thread = "1700000030.000000"
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "the build is slow", "channel": "C0000DEP", "channel_type": "channel", "ts": thread})
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "since monday", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000031.000000", "thread_ts": thread})
	send("slack:C0000DEP/"+thread, "Looking.", "cc-00000001")
	say(t, o, laptop, "E3", "U0000ALX", "try the cache", "C0000DEP", "channel", "1700000032.000000", thread, 1)
	send("slack:C0000DEP/"+thread, "I can help.", "cc-00000002")
	waitFor(t, "the first agent to hear the second", func() bool { return laptop.SentCount() == 2 })
	check := quiet(t, fs, laptop, "an edit of a message said before any agent was in the thread")
	o.slackEvent(t, "E4", edit("U0000ALX", "the build is slow", "the build is very slow", "C0000DEP", "channel", thread, thread))
	o.slackEvent(t, "E5", edit("U0000ALX", "since monday", "since tuesday", "C0000DEP", "channel", "1700000031.000000", thread))
	check()
	o.slackEvent(t, "E6", edit("U0000ALX", "try the cache", "try the remote cache", "C0000DEP", "channel", "1700000032.000000", thread))
	waitFor(t, "the edit to reach the first agent", func() bool { return len(laptop.Heard("cc-00000001", "try the remote cache")) == 1 })

	// The first agent had the DM when the message was said there, and the second has it now.
	send("@alex", "Which region?", "cc-00000001")
	say(t, o, laptop, "E7", "U0000ALX", "us-east", "D0000ALX", "im", "1700000050.000000", "", 4)
	send("@alex", "Which day?", "cc-00000002")
	o.slackEvent(t, "E8", edit("U0000ALX", "us-east", "us-west, sorry", "D0000ALX", "im", "1700000050.000000", ""))
	waitFor(t, "the edit to reach the agent that asked", func() bool { return len(laptop.Heard("cc-00000001", "us-west, sorry")) == 1 })
	time.Sleep(300 * time.Millisecond)
	for _, text := range []string{"try the remote cache", "us-west, sorry"} {
		if got := laptop.Heard("cc-00000002", text); len(got) != 0 {
			t.Fatalf("the agent that came later was told of an edit of a message it never had: %v", got)
		}
	}
}

// A message edited before its agent has it, while a model still reads it, is followed by its edit once it is
// there: the agent is not left with the old wording.
func TestAnEditMadeBeforeTheMessageArrivesFollowsIt(t *testing.T) {
	o, _, laptop, c, ext := slackOrgExt(t)
	ctx := context.Background()
	reading, read := make(chan struct{}), make(chan struct{})
	ext.Classify = func(context.Context, string) (bool, error) {
		close(reading)
		<-read
		return false, nil
	}
	if err := c.Post(ctx, "slack/mode", map[string]string{"mode": slack.ModeAuto}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(ctx, pool.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	ts := slackTS(1)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east", "channel": "D0000ALX", "channel_type": "im", "ts": ts})
	<-reading
	o.slackEvent(t, "E2", edit("U0000ALX", "us-east", "us-west, sorry", "D0000ALX", "im", ts, ""))
	time.Sleep(100 * time.Millisecond)
	close(read)
	waitFor(t, "the message and its edit", func() bool { return laptop.SentCount() == 2 })
	time.Sleep(time.Second)
	laptop.Mu.Lock()
	defer laptop.Mu.Unlock()
	if len(laptop.Sent) != 2 || strings.Contains(laptop.Sent[0].Text, "edited") || !strings.Contains(laptop.Sent[1].Text, "> us-east\nIt now says:\n\nus-west, sorry") {
		t.Fatalf("agent got %+v, want the message, then its edit once", laptop.Sent)
	}
}

// Slack may tell of an edit before the message it is of is looked at: the edit waits for it.
func TestAnEditHeardBeforeItsMessageFollowsIt(t *testing.T) {
	o, _, laptop, c := slackOrg(t)
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	ts := slackTS(1)
	o.slackEvent(t, "E2", edit("U0000ALX", "us-east", "us-west, sorry", "D0000ALX", "im", ts, ""))
	time.Sleep(200 * time.Millisecond)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east", "channel": "D0000ALX", "channel_type": "im", "ts": ts})
	waitFor(t, "the message and its edit", func() bool { return laptop.SentCount() == 2 })
	laptop.Mu.Lock()
	defer laptop.Mu.Unlock()
	if strings.Contains(laptop.Sent[0].Text, "edited") || !strings.Contains(laptop.Sent[1].Text, "now says:\n\nus-west, sorry") {
		t.Fatalf("agent got %+v, want the message, then its edit", laptop.Sent)
	}
}

// An edit reaches each agent on its own: one on a machine that takes nothing in does not hold it from another.
func TestAnEditIsNotHeldUpByASlowMachine(t *testing.T) {
	o, _, laptop, c := slackOrg(t)
	ctx := context.Background()
	desk := &fakeMachine{Name: "desk", AgentList: []pool.Agent{agent("desk", "cc-00000002", "/work/site", "main", "", "2026-11-17T10:00:00Z")}}
	dc := o.Join(desk)
	waitFor(t, "the desk's agent", func() bool { return len(o.Server.Agents("acme")) == 2 })
	out, err := c.Send(ctx, pool.SendRequest{To: "#deploys", Text: "Which region?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	thread := out.Results[0].ID
	if _, err := dc.Send(ctx, pool.SendRequest{To: thread, Text: "I need it too", Agent: "cc-00000002"}); err != nil {
		t.Fatal(err)
	}
	ts := strings.TrimPrefix(thread, "slack:C0000DEP/")
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000020.000000", "thread_ts": ts})
	for m, id := range map[*fakeMachine]string{laptop: "cc-00000001", desk: "cc-00000002"} {
		waitFor(t, "the reply on "+m.Name, func() bool { return len(m.Heard(id, "us-east")) == 1 })
	}
	for i, m := range []*fakeMachine{laptop, desk} {
		other, id := []*fakeMachine{desk, laptop}[i], []string{"cc-00000002", "cc-00000001"}[i]
		text := []string{"us-west", "eu-west"}[i]
		m.Mu.Lock()
		o.slackEvent(t, "E"+text, with(edit("U0000ALX", "us-east", text, "C0000DEP", "channel", "1700000020.000000", ts), func(now map[string]any) {
			now["edited"] = map[string]any{"user": "U0000ALX", "ts": "170000090" + string(rune('1'+i)) + ".000000"}
		}))
		var got []pool.LocalSend
		for end := time.Now().Add(3 * time.Second); len(got) == 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			got = other.Heard(id, "now says:\n\n"+text)
		}
		m.Mu.Unlock()
		if len(got) != 1 {
			t.Fatalf("with %s slow, the agent on %s got %v, want the edit", m.Name, other.Name, got)
		}
		waitFor(t, "the edit on "+m.Name, func() bool { return m.SentCount() >= 2+i })
	}
}

// Of two hires a message is for, one has it before the other: an edit reaches both once both have it.
func TestAnEditReachesAnAgentThatGetsTheMessageLate(t *testing.T) {
	o := staffedOrg(t)
	read := make(chan struct{})
	o.ext.Relevant = func(_ context.Context, l extensionapi.Listener, _ string) (bool, string, error) {
		if l.Name == "slow" {
			<-read
		}
		return true, "", nil
	}
	if err := o.c.Post(context.Background(), "slack/mode", map[string]string{"mode": slack.ModeAuto}, nil); err != nil {
		t.Fatal(err)
	}
	prompt := "You watch deploys."
	quick := o.create(t, o.c, hires.Settings{Name: "quick", Channels: []string{hires.All}, Prompt: &prompt})
	slow := o.create(t, o.c, hires.Settings{Name: "slow", Channels: []string{hires.All}, Prompt: &prompt})
	ts := slackTS(1)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "the deploy is failing", "channel": "C0000DEP", "channel_type": "channel", "ts": ts})
	waitFor(t, "the first hire's answer", func() bool { return len(o.posts()) == 1 })
	o.slackEvent(t, "E2", edit("U0000ALX", "the deploy is failing", "the deploy to prod is failing", "C0000DEP", "channel", ts, ""))
	time.Sleep(100 * time.Millisecond)
	close(read)
	for _, id := range []string{quick, slow} {
		if got := said(t, o.c, id, "the deploy to prod is failing"); !strings.Contains(got, "already given (ts "+ts+")") {
			t.Fatalf("%s was told %q, want the edit", id, got)
		}
	}
}

// Two edits of one message reach the agent in the order they were made, though the first takes longer to hand
// over (Slack is slow to name whom it mentions); one that comes after a later one is dropped.
func TestEditsOfAMessageArriveInOrder(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	out, err := c.Send(context.Background(), pool.SendRequest{To: "#deploys", Text: "Which region?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	thread := strings.TrimPrefix(out.Results[0].ID, "slack:C0000DEP/")
	say(t, o, laptop, "E1", "U0000ALX", "us-east", "C0000DEP", "channel", "1700000020.000000", thread, 1)
	waitFor(t, "the message to be marked", func() bool { return len(fs.called("reactions.add")) == 1 })
	edited := func(id, was, now, at string) {
		o.slackEvent(t, id, with(edit("U0000ALX", was, now, "C0000DEP", "channel", "1700000020.000000", thread), func(now map[string]any) {
			now["edited"] = map[string]any{"user": "U0000ALX", "ts": at}
		}))
	}
	fs.mu.Lock() // Slack answers nothing for a moment
	edited("E2", "us-east", "us-west, as <@U0000BOB> said", "1700000901.000000")
	time.Sleep(200 * time.Millisecond)
	edited("E3", "us-west, as <@U0000BOB> said", "eu-west", "1700000903.000000")
	time.Sleep(300 * time.Millisecond)
	fs.mu.Unlock()
	waitFor(t, "both edits", func() bool { return laptop.SentCount() == 3 })
	edited("E4", "us-east", "eu-central", "1700000902.000000")
	time.Sleep(500 * time.Millisecond)
	laptop.Mu.Lock()
	defer laptop.Mu.Unlock()
	if len(laptop.Sent) != 3 || !strings.Contains(laptop.Sent[1].Text, "now says:\n\nus-west") || !strings.Contains(laptop.Sent[2].Text, "now says:\n\neu-west") {
		t.Fatalf("agent got %+v, want the two edits in order and not the late one", laptop.Sent)
	}
}

// An edit that puts a mention of a bot into a message a model is still reading for its agent waits to see
// what comes of it: an edit of the message when the agent overheard it, and else a mention.
func TestAnEditThatMentionsABotWaitsForWhatItsAgentMayOverhear(t *testing.T) {
	o := newStaffed(t, false)
	reading, read := make(chan struct{}, 2), make(chan struct{})
	o.ext.Relevant = func(_ context.Context, _ extensionapi.Listener, text string) (bool, string, error) {
		reading <- struct{}{}
		<-read
		return strings.Contains(text, "deploy"), "", nil
	}
	prompt := "You watch deploys."
	ops := o.create(t, o.c, hires.Settings{Name: "ops", Prompt: &prompt})
	app := o.ownBot(t, "ops")
	said1, said2 := slackTS(1), slackTS(2)
	for id, m := range map[string][2]string{"E1": {"the deploy is failing", said1}, "E2": {"lunch?", said2}} {
		o.botEvent(t, app, "own-signing", id, map[string]any{"type": "message", "user": "U0000ALX", "text": m[0], "channel": "C0000DEP", "channel_type": "channel", "ts": m[1]})
		<-reading
	}
	o.botEvent(t, app, "own-signing", "E3", edit("U0000ALX", "the deploy is failing", "<@U0000BOT> the deploy to prod is failing", "C0000DEP", "channel", said1, ""))
	o.botEvent(t, app, "own-signing", "E4", edit("U0000ALX", "lunch?", "<@U0000BOT> lunch at noon?", "C0000DEP", "channel", said2, ""))
	time.Sleep(200 * time.Millisecond)
	if got := o.posts(); len(got) != 0 {
		t.Fatalf("it answered %v before the message was read", got)
	}
	close(read)
	if got := said(t, o.c, ops, "@Ops the deploy to prod is failing"); !strings.Contains(got, "already given (ts "+said1+")") {
		t.Fatalf("it was told %q, want an edit of what it overheard", got)
	}
	if got := said(t, o.c, ops, "@Ops lunch at noon?"); strings.Contains(got, "already given") {
		t.Fatalf("it was told %q, want a mention", got)
	}
	time.Sleep(300 * time.Millisecond)
	if got := o.posts(); len(got) != 3 {
		t.Fatalf("it posted %v, want answers to what it overheard, its edit, and the mention", got)
	}
}

// A message that reached no agent has no edit to pass on: one whose agent had ended.
func TestAnEditOfAMessageThatWasNotDeliveredIsIgnored(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	send := func() {
		t.Helper()
		if _, err := c.Send(context.Background(), pool.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
			t.Fatal(err)
		}
	}
	send()
	laptop.Mu.Lock()
	agents := laptop.AgentList
	laptop.AgentList = nil
	laptop.Mu.Unlock()
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "us-east", "channel": "D0000ALX", "channel_type": "im", "ts": "1700000020.000000"})
	waitFor(t, "the notice that the agent ended", func() bool { return len(fs.called("chat.postMessage")) == 2 })
	waitFor(t, "the mark taken off", func() bool { return len(fs.called("reactions.remove")) == 1 })
	laptop.Mu.Lock()
	laptop.AgentList = agents
	laptop.Mu.Unlock()
	send()
	check := quiet(t, fs, laptop, "an edit of a message that was not delivered")
	o.slackEvent(t, "E2", edit("U0000ALX", "us-east", "us-west", "D0000ALX", "im", "1700000020.000000", ""))
	check()
}

// Slack says a message changed for more than a person's edit of its text: a link unfurled, an app updated
// its own message, the app's own user, a message with nothing said before. None reaches an agent.
func TestAChangeThatIsNotAPersonsEditOfTheTextIsIgnored(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "@alex", Text: "Which region?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	dm := func(was, now string) map[string]any {
		return edit("U0000ALX", was, now, "D0000ALX", "im", "1700000020.000000", "")
	}
	say(t, o, laptop, "E0", "U0000ALX", "one", "D0000ALX", "im", "1700000020.000000", "", 1)
	waitFor(t, "the DM to be marked", func() bool { return len(fs.called("reactions.add")) == 1 })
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
	waitFor(t, "a person's edit to reach the agent", func() bool { return laptop.SentCount() == 2 })
}

// Someone whose messages may not reach the org's agents does not reach them by editing one, and is told
// nothing: a person not linked to an org that takes only linked people, and, in an org open to its
// workspace, a person of another workspace or anyone in a channel shared with another organization.
func TestAnEditByAPersonWhoMayNotReachAgentsIsIgnored(t *testing.T) {
	o, fs, laptop, c := slackOrg(t)
	ctx := context.Background()
	out, err := c.Send(ctx, pool.SendRequest{To: "#deploys", Text: "May I ship v2?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:C0000DEP/")
	at := map[string]string{"U0000ALX": "1700000011.000000", "U0000BOB": "1700000012.000000"}
	reply := func(user string) map[string]any {
		return edit(user, "no", "yes", "C0000DEP", "channel", at[user], ts)
	}
	shared := func(id string, ev map[string]any) {
		t.Helper()
		o.slackEnvelope(t, map[string]any{"type": "event_callback", "team_id": "T1", "event_id": id, "is_ext_shared_channel": true, "event": ev})
	}

	// Both said something the agent was given, while anyone in the workspace could.
	say(t, o, laptop, "E5", "U0000ALX", "no", "C0000DEP", "channel", at["U0000ALX"], ts, 1)
	say(t, o, laptop, "E6", "U0000BOB", "no", "C0000DEP", "channel", at["U0000BOB"], ts, 2)
	waitFor(t, "both to be marked", func() bool { return len(fs.called("reactions.add")) == 2 })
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
	waitFor(t, "a linked person's edit to reach the agent", func() bool { return laptop.SentCount() == 3 })
}

// slackEnvelope sends a whole envelope as the shared app, as slackEvent sends an event.
func (o *org) slackEnvelope(t *testing.T, env map[string]any) {
	t.Helper()
	body, _ := json.Marshal(env)
	req, _ := http.NewRequest("POST", o.Srv.URL+"/v1/slack/events", bytes.NewReader(body))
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
	o.ext.Relevant = func(_ context.Context, _ extensionapi.Listener, text string) (bool, string, error) {
		return strings.Contains(text, "deploy"), "", nil
	}
	prompt := "You watch deploys."
	ops := o.create(t, o.c, hires.Settings{Name: "ops", Prompt: &prompt})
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

	// A mention edited into a message the bot never took to its agent is a mention, heard once, however
	// Slack tells of it.
	late := map[string]any{"type": "app_mention", "user": "U0000ALX", "text": "<@U0000BOT> lunch after the deploy?", "channel": "C0000DEP", "channel_type": "channel",
		"ts": lunch, "edited": map[string]any{"user": "U0000ALX", "ts": "1700000960.000000"}}
	send(late)
	send(with(edit("U0000ALX", "lunch after the deploy?", "<@U0000BOT> lunch after the deploy?", "C0000DEP", "channel", lunch, ""), func(now map[string]any) {
		now["edited"] = map[string]any{"user": "U0000ALX", "ts": "1700000960.000000"}
	}))
	send(late)
	if got := answers(9, "@Ops lunch after the deploy?"); got["thread_ts"] != lunch {
		t.Fatalf("it answered a mention an edit made with %v, want it in a thread under the message", got)
	}
	if got := said(t, o.c, ops, "@Ops lunch after the deploy?"); strings.Contains(got, "already given") {
		t.Fatalf("it was told %q, want a mention, not an edit of a message it never had", got)
	}

	// In a group DM a bot is told of mentions and of nothing that changed, and Slack does not say there what
	// kind of conversation it is: an edited mention is all the bot hears, so its agent hears it.
	send(map[string]any{"type": "app_mention", "user": "U0000ALX", "text": "<@U0000BOT> join the call?", "channel": "G0000MPIM", "ts": "1700000080.000000",
		"edited": map[string]any{"user": "U0000ALX", "ts": "1700000970.000000"}})
	if got := answers(10, "@Ops join the call?"); got["channel"] != "G0000MPIM" {
		t.Fatalf("it answered an edited mention in a group DM with %v, want it there", got)
	}
}
