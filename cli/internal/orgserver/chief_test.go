package orgserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/chief"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/sandbox"
)

// A chief of staff's tests run it with a stand-in for its host (host.mjs on pi-durable): this test
// binary, started again with FAKE_HOST set, speaking the host's JSON lines. It has no model. It does
// what a model would be told to: it answers a Slack message with message_slack and an agent with
// message_agent, and does what a message spells out ("run: CMD", "post in TO: TEXT", "list agents"),
// through the same /chief/tool calls the real tools make, with the credential the server gave it. What
// a spelled-out tool says back goes in its transcript. Like pi-durable it keeps the conversation in its
// storage, commits a message before it works on it, and takes a message submitted twice as one. Like
// host.mjs it sends each commit to the server before it makes it to its file, and opens the file as
// the server says.

func TestMain(m *testing.M) {
	if os.Getenv("FAKE_HOST") != "" {
		fakeHost(os.Args[1:])
		return
	}
	os.Exit(m.Run())
}

// fakeHostPath writes the launcher the server runs as Deno.
func fakeHostPath(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "deno")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nFAKE_HOST=1 exec '"+self+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// fakeRow is one line of the stand-in's storage: a message, or that the message ID is answered. Each is
// one commit, Seq, named Commit.
type fakeRow struct {
	Seq    int64  `json:"seq"`
	Commit string `json:"commit"`
	ID     string `json:"id,omitempty"`
	Role   string `json:"role"`
	Text   string `json:"text,omitempty"`
}

// fakeLine is one line from the server.
type fakeLine struct {
	Type, ID, Text, Path, Error string
	Replace                     *string
	Entries                     []struct {
		Seq      int64
		ID, Data string
	}
}

func fakeHost(args []string) {
	key := ""
	for _, name := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY", "CONTEXT_DROP_MODEL_KEY"} {
		key += os.Getenv(name)
	}
	if slices.Contains(args, "--check") {
		// The one prompt that tries a model before a chief is made.
		if strings.Contains(key, "wrong") {
			fmt.Fprintln(os.Stderr, `model_error: 401 {"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
			os.Exit(1)
		}
		return
	}
	store, given := os.Getenv("CHIEF_STORE"), strings.Split(os.Getenv("CHIEF_TOOLS"), ",")
	out := json.NewEncoder(os.Stdout)
	in := bufio.NewReader(os.Stdin)
	// next returns the server's next line of one type, or of any; lines passed over are kept for later.
	var later []fakeLine
	next := func(kind string) fakeLine {
		if kind == "" && len(later) > 0 {
			line := later[0]
			later = later[1:]
			return line
		}
		for {
			raw, err := in.ReadBytes('\n')
			if err != nil {
				os.Exit(0) // the server is gone
			}
			var line fakeLine
			if json.Unmarshal(raw, &line) != nil {
				continue
			}
			if kind == "" || line.Type == kind {
				return line
			}
			later = append(later, line)
		}
	}
	write := func(row fakeRow) {
		f, err := os.OpenFile(store, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			os.Exit(1)
		}
		defer f.Close()
		_ = json.NewEncoder(f).Encode(row)
	}
	// The file is opened as the server says: replaced when it is not the log's, then brought up to it.
	var rows []fakeRow
	for restored := false; ; restored = true {
		rows = nil
		if raw, err := os.ReadFile(store); err == nil {
			for _, line := range bytes.Split(raw, []byte("\n")) {
				var row fakeRow
				if json.Unmarshal(line, &row) == nil && row.Role != "" {
					rows = append(rows, row)
				}
			}
		}
		var last fakeRow
		if len(rows) > 0 {
			last = rows[len(rows)-1]
		}
		_ = out.Encode(map[string]any{"type": "open", "seq": last.Seq, "id": last.Commit, "restored": restored})
		opened := next("opened")
		if opened.Error != "" {
			os.Exit(1)
		}
		if opened.Replace != nil {
			_ = os.Remove(store)
			if *opened.Replace != "" {
				_ = os.Rename(*opened.Replace, store)
			}
			continue
		}
		for _, e := range opened.Entries {
			var row fakeRow
			_ = json.Unmarshal([]byte(e.Data), &row)
			rows = append(rows, row)
			write(row)
		}
		break
	}
	commit := func(row fakeRow) {
		if len(rows) > 0 {
			row.Seq = rows[len(rows)-1].Seq
		}
		row.Seq, row.Commit = row.Seq+1, fmt.Sprint(time.Now().UnixNano())
		data, _ := json.Marshal(row)
		_ = out.Encode(map[string]any{"type": "commit", "seq": row.Seq, "id": row.Commit, "data": string(data)})
		if next("committed").Error != "" {
			os.Exit(1)
		}
		rows = append(rows, row)
		write(row)
	}
	has := func(id, role string) bool {
		return slices.ContainsFunc(rows, func(r fakeRow) bool { return r.ID == id && r.Role == role })
	}
	// tool calls one of the chief's tools as host.mjs does, when it was given it, and says what came back.
	tool := func(name string, args map[string]any) string {
		if !slices.Contains(given, name) {
			return "no such tool"
		}
		raw, _ := json.Marshal(map[string]any{"tool": name, "args": args})
		req, _ := http.NewRequest("POST", os.Getenv("CONTEXT_DROP_API")+"/v1/"+os.Getenv("CONTEXT_DROP_ORG")+"/chief/tool", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+os.Getenv("CONTEXT_DROP_TOKEN"))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err.Error()
		}
		defer resp.Body.Close()
		var res struct {
			Text  string `json:"text"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&res)
		if res.Error.Message != "" {
			return "refused: " + res.Error.Message
		}
		return res.Text
	}
	channel := regexp.MustCompile(`(?m)^channel: (\S+)$`)
	thread := regexp.MustCompile(`(?m)^thread: (\S+)$`)
	fromAgent := regexp.MustCompile(`From agent (\S+)\.`)
	postIn := regexp.MustCompile(`^post in (\S+): (.*)$`)
	_ = out.Encode(map[string]string{"type": "ready"})
	for {
		cmd := next("")
		switch cmd.Type {
		case "stop":
			return
		case "read":
			entries := []map[string]string{}
			for _, r := range rows {
				if r.Role == "user" || r.Role == "assistant" {
					entries = append(entries, map[string]string{"role": r.Role, "text": r.Text, "time": time.Now().UTC().Format(time.RFC3339)})
				}
			}
			_ = out.Encode(map[string]any{"type": "entries", "id": cmd.ID, "entries": entries})
		case "snapshot":
			raw, _ := os.ReadFile(store)
			_ = os.WriteFile(cmd.Path, raw, 0o600)
			var seq int64
			if len(rows) > 0 {
				seq = rows[len(rows)-1].Seq
			}
			_ = out.Encode(map[string]any{"type": "snapshot", "id": cmd.ID, "seq": seq})
		case "submit":
			// A message the storage already holds was committed by an earlier host, which did not finish it.
			fresh := !has(cmd.ID, "user")
			if fresh {
				commit(fakeRow{ID: cmd.ID, Role: "user", Text: cmd.Text})
			}
			said := cmd.Text[strings.LastIndex(cmd.Text, "\n")+1:]
			if said == "stall once" && fresh {
				_ = os.WriteFile("stalled", nil, 0o600)
				continue // the host that takes this message never finishes it, as when its server is stopped
			}
			if said == "die once" && fresh {
				os.Exit(1) // the host that takes this message dies in the middle of it
			}
			if said == "lose the disk once" && fresh {
				// The host dies in the middle of the message and its file goes with it, as when a server
				// with no lasting disk stops without warning.
				_ = os.Remove(store)
				os.Exit(1)
			}
			if !has(cmd.ID, "done") {
				switch m := postIn.FindStringSubmatch(said); {
				case strings.HasPrefix(said, "run: "):
					commit(fakeRow{Role: "assistant", Text: "tool bash: " + tool("bash", map[string]any{"command": strings.TrimPrefix(said, "run: ")})})
				case m != nil:
					commit(fakeRow{Role: "assistant", Text: "tool message_slack: " + tool("message_slack", map[string]any{"to": m[1], "text": m[2]})})
				case said == "list agents":
					commit(fakeRow{Role: "assistant", Text: "tool list_agents: " + tool("list_agents", map[string]any{})})
				case channel.MatchString(cmd.Text):
					args := map[string]any{"to": channel.FindStringSubmatch(cmd.Text)[1], "text": "you said: " + said}
					if m := thread.FindStringSubmatch(cmd.Text); m != nil {
						args["thread"] = m[1]
					}
					tool("message_slack", args)
				case fromAgent.MatchString(cmd.Text):
					tool("message_agent", map[string]any{"id": fromAgent.FindStringSubmatch(cmd.Text)[1], "text": "you said: " + said})
				}
				commit(fakeRow{Role: "assistant", Text: "handled: " + said})
				commit(fakeRow{ID: cmd.ID, Role: "done"})
			}
			_ = out.Encode(map[string]string{"type": "settled", "id": cmd.ID})
		}
	}
}

// staffed is an org on Slack whose server can run chiefs of staff, with one laptop agent.
type staffed struct {
	*org
	slack  *fakeSlack
	laptop *fakeMachine
	c      pool.Client
	// dir is where the server keeps chiefs' storage.
	dir string
}

func newChief(t *testing.T, dir string) *chief.Ext {
	return &chief.Ext{Deno: fakeHostPath(t), Runtime: t.TempDir(), Dir: dir, Every: 20 * time.Millisecond}
}

func staffedOrg(t *testing.T, exts ...*chief.Ext) *staffed {
	t.Helper()
	fs := &fakeSlack{}
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)
	ext := &slack.Ext{ClientID: "cid", ClientSecret: "csecret", SigningSecret: "signing", API: api.URL}
	dir := t.TempDir()
	ch := newChief(t, dir)
	if len(exts) > 0 {
		ch = exts[0]
	}
	o := newOrg(t, ext, ch)
	if err := ext.Connect(slack.Workspace{Org: "acme", TeamID: "T1", TeamName: "Acme", BotUserID: "U0000BOT"}, "xoxb-secret"); err != nil {
		t.Fatal(err)
	}
	laptop := &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	c := o.join(laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(o.server.agents("acme")) == 1 })
	return &staffed{org: o, slack: fs, laptop: laptop, c: c, dir: ch.Dir}
}

// create makes a chief of staff from c, with a key of the org's own unless the settings name one, and
// waits until it is listed.
func (o *staffed) create(t *testing.T, c pool.Client, in chief.Settings) string {
	t.Helper()
	if in.Key == "" {
		in.Key = "sk-ant-right"
	}
	var st chief.Status
	if err := c.Post(context.Background(), "chief/create", in, &st); err != nil {
		t.Fatal(err)
	}
	if st.Agent != chief.AgentID("acme", in.Name) {
		t.Fatalf("made, the status is %+v", st)
	}
	waitFor(t, "the chief among the org's agents", func() bool {
		return slices.ContainsFunc(o.server.agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
	})
	return st.Agent
}

// ops makes the org's chief of staff, ops, from the laptop.
func (o *staffed) ops(t *testing.T) string { return o.create(t, o.c, chief.Settings{Name: "ops"}) }

// posts are the messages the app posted on Slack.
func (o *staffed) posts() []map[string]any { return o.slack.called("chat.postMessage") }

func (o *staffed) dm(t *testing.T, id, text, ts string) {
	t.Helper()
	o.slackEvent(t, id, map[string]any{"type": "message", "user": "U0000AVY", "text": text, "channel": "D0000AVY", "channel_type": "im", "ts": ts})
}

// said returns the chief's transcript entry that starts with prefix, once there is one.
func said(t *testing.T, c pool.Client, agent, prefix string) string {
	t.Helper()
	var got string
	waitFor(t, "the chief's "+prefix, func() bool {
		res, err := c.Read(context.Background(), agent, pool.ReadOptions{})
		if err != nil {
			return false
		}
		for _, e := range res.Entries {
			if strings.Contains(e.Text, prefix) && !strings.HasPrefix(e.Text, "handled: ") {
				got = e.Text
			}
		}
		return got != ""
	})
	return got
}

func TestADMToTheAppIsAnsweredByTheChiefAsTheApp(t *testing.T) {
	o := staffedOrg(t)
	o.ops(t)
	o.dm(t, "E1", "what is everyone doing?", "1700000020.000000")
	waitFor(t, "the chief's answer on Slack", func() bool { return len(o.posts()) == 1 })
	got := o.posts()[0]
	if got["channel"] != "D0000AVY" || got["text"] != "you said: what is everyone doing?" || got["thread_ts"] != nil {
		t.Fatalf("it posted %v, want its answer in the DM and nothing added to it", got)
	}
	// An agent posts under its own name; a chief is the app, so it posts as the app.
	if got["username"] != nil || got["icon_url"] != nil {
		t.Fatalf("it posted under %v, want the app's own name and picture", got["username"])
	}
	if o.laptop.sentCount() != 0 {
		t.Fatal("the DM also went to an agent on a machine")
	}
}

func TestAMentionIsAnsweredInAThreadThatStaysTheChiefs(t *testing.T) {
	o := staffedOrg(t)
	o.ops(t)
	// A channel message that does not name the app is still nobody's.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000AVY", "text": "lunch?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"})
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000AVY", "text": "<@U0000BOT> who has the login bug?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000031.000000"})
	waitFor(t, "the answer to the mention", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; got["channel"] != "C0000DEP" || got["thread_ts"] != "1700000031.000000" {
		t.Fatalf("it posted %v, want a reply in a thread under the mention", got)
	}
	// A reply in that thread needs no second mention.
	o.slackEvent(t, "E3", map[string]any{"type": "message", "user": "U0000AVY", "text": "and the signup one?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000032.000000", "thread_ts": "1700000031.000000"})
	waitFor(t, "the answer in the thread", func() bool { return len(o.posts()) == 2 })
	if got := o.posts()[1]; got["text"] != "you said: and the signup one?" || got["thread_ts"] != "1700000031.000000" {
		t.Fatalf("it posted %v, want the thread's next answer", got)
	}
}

func TestAnAgentsThreadStaysItsOwnWhileTheDMGoesToTheChief(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	ctx := context.Background()
	out, err := o.c.Send(ctx, pool.SendRequest{To: "@avyay", Text: "Which region?", Agent: "cc-00000001"})
	if err != nil {
		t.Fatal(err)
	}
	ts := strings.TrimPrefix(out.Results[0].ID, "slack:D0000AVY/")
	// The answer in the agent's thread is the agent's.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000AVY", "text": "us-east", "channel": "D0000AVY", "channel_type": "im", "ts": "1700000041.000000", "thread_ts": ts})
	waitFor(t, "the thread reply to reach the agent", func() bool { return o.laptop.sentCount() == 1 })
	// Outside the thread, the DM is with the app: the chief gets it, told who may be waiting.
	o.dm(t, "E2", "actually eu-west", "1700000042.000000")
	got := said(t, o.c, front, "Slack message from")
	if !strings.Contains(got, "actually eu-west") || !strings.Contains(got, "Agent laptop/cc-00000001 last messaged this person") {
		t.Fatalf("the chief was told %q, want the message and the agent that may be waiting on the answer", got)
	}
	if o.laptop.sentCount() != 1 {
		t.Fatal("the DM outside the agent's thread reached the agent as well")
	}
}

func TestWithNoChiefAMentionNobodyWaitsOnIsToldSo(t *testing.T) {
	o := staffedOrg(t)
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000AVY", "text": "<@U0000BOT> status?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000050.000000"})
	waitFor(t, "a reply to the mention", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; !strings.Contains(got["text"].(string), "No agent is waiting") {
		t.Fatalf("the mention got %v, want to be told nobody is waiting", got)
	}
}

func TestAnAgentAndTheChiefMessageEachOther(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	if _, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: front}, Text: "the deploy is done", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the chief's answer to the agent", func() bool { return o.laptop.sentCount() == 1 })
	o.laptop.mu.Lock()
	defer o.laptop.mu.Unlock()
	// It answers as itself, so the agent's reply finds it again.
	if got := o.laptop.sent[0]; got.ID != "cc-00000001" || got.Text != "you said: the deploy is done" || got.ReplyTo != front {
		t.Fatalf("the agent got %+v, want the chief's answer, from %s", got, front)
	}
}

func TestATakenAwayToolIsNotTheChiefsToUse(t *testing.T) {
	o := staffedOrg(t)
	front := o.create(t, o.c, chief.Settings{Name: "ops", Deny: []string{"message_agent"}})
	ctx := context.Background()
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: "ping", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	// It still answers on Slack, which was not taken away; by then the agent's message is behind it.
	o.dm(t, "E1", "still there?", "1700000060.000000")
	waitFor(t, "the chief's answer on Slack", func() bool { return len(o.posts()) == 1 })
	if o.laptop.sentCount() != 0 {
		t.Fatal("it messaged an agent without the tool for it")
	}
}

func TestAChiefPostsOnlyInTheChannelsItWasGiven(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	ctx := context.Background()
	send := func(text string) {
		t.Helper()
		if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	send("post in C0000DEP: the deploy is out")
	if got := said(t, o.c, front, "tool message_slack:"); !strings.Contains(got, "refused") || !strings.Contains(got, "was not given Slack channel C0000DEP") {
		t.Fatalf("posting in a channel it was not given said %q, want it refused", got)
	}
	if len(o.posts()) != 0 {
		t.Fatalf("it posted %v in a channel it was not given", o.posts())
	}
	// Given the channel, it posts there.
	if err := o.c.Post(ctx, "chief/edit", chief.Settings{Name: "ops", Channels: []string{"C0000DEP"}}, nil); err != nil {
		t.Fatal(err)
	}
	send("post in C0000DEP: now it is out")
	waitFor(t, "the post in the channel it was given", func() bool { return len(o.posts()) == 1 })
	if got := o.posts()[0]; got["channel"] != "C0000DEP" || got["text"] != "now it is out" {
		t.Fatalf("it posted %v", got)
	}
}

func TestTrafficInAChannelDoesNotGiveAChiefThatChannel(t *testing.T) {
	o := staffedOrg(t)
	front := o.ops(t)
	// Messages the app does not take for the chief: nobody is addressing it in this channel.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000AVY", "text": "lunch?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000030.000000"})
	time.Sleep(300 * time.Millisecond)
	if _, err := o.c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: front}, Text: "post in C0000DEP: hello"}); err != nil {
		t.Fatal(err)
	}
	if got := said(t, o.c, front, "tool message_slack:"); !strings.Contains(got, "refused") {
		t.Fatalf("posting in a channel that only had traffic said %q, want it refused", got)
	}
	if len(o.posts()) != 0 {
		t.Fatalf("it posted %v", o.posts())
	}
}

// people gives the laptop to Ada and a desk to Bob, each linked to their Slack account from their own
// machine, and returns the desk's client.
func (o *staffed) people(t *testing.T) (desk *fakeMachine, c pool.Client) {
	t.Helper()
	desk = &fakeMachine{name: "desk", agents: []pool.Agent{agent("desk", "cc-00000002", "/work/site", "main", "", "2026-11-17T10:00:00Z")}}
	c = o.join(desk)
	db := o.server.store.db
	for _, p := range []struct{ id, name, machine string }{{"u_ada", "Ada", "laptop"}, {"u_bob", "Bob", "desk"}} {
		if _, err := db.Exec(`INSERT INTO users (id, email, name, created_at) VALUES (?, ?, ?, ?)`, p.id, p.id+"@example.com", p.name, now()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES ('acme', ?, ?)`, p.machine, p.id); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if err := o.c.Post(ctx, "slack/members", map[string]string{"op": "add", "user": "@avyay"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Post(ctx, "slack/members", map[string]string{"op": "add", "user": "@bob"}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the desk's agents", func() bool { return len(o.server.agents("acme")) == 2 })
	return desk, c
}

func TestAPersonsDMGoesToTheirOwnChiefAndEveryoneElsesToTheOrgs(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	org := o.ops(t)
	mine := o.create(t, o.c, chief.Settings{Name: "ada", Personal: true})
	o.dm(t, "E1", "what am I on today?", "1700000070.000000")
	if got := said(t, o.c, mine, "Slack message from"); !strings.Contains(got, "what am I on today?") {
		t.Fatalf("Ada's chief was told %q", got)
	}
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000BOB", "text": "who is on call?", "channel": "D0000BOB", "channel_type": "im", "ts": "1700000071.000000"})
	if got := said(t, o.c, org, "Slack message from"); !strings.Contains(got, "who is on call?") {
		t.Fatalf("the org's chief was told %q", got)
	}
	res, err := o.c.Read(context.Background(), org, pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "what am I on today?") }) {
		t.Fatal("Ada's DM reached the org's chief too")
	}
}

func TestAPersonalChiefReachesOnlyItsPersonAndTheirMachines(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	mine := o.create(t, o.c, chief.Settings{Name: "ada", Personal: true})
	ctx := context.Background()
	send := func(c pool.Client, text string) error {
		_, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: mine}, Text: text})
		return err
	}
	// It reads the agents on Ada's machines, not Bob's.
	if err := send(o.c, "list agents"); err != nil {
		t.Fatal(err)
	}
	if got := said(t, o.c, mine, "tool list_agents:"); !strings.Contains(got, "laptop/cc-00000001") || strings.Contains(got, "desk/") {
		t.Fatalf("Ada's chief listed %q, want her laptop's agent and none of Bob's", got)
	}
	// It DMs Ada, and not Bob.
	if err := send(o.c, "post in @bob: hello"); err != nil {
		t.Fatal(err)
	}
	if got := said(t, o.c, mine, "tool message_slack:"); !strings.Contains(got, "messages only Ada directly") {
		t.Fatalf("DMing Bob said %q, want it refused", got)
	}
	if err := send(o.c, "post in @avyay: hello"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the DM to Ada", func() bool { return len(o.posts()) == 1 })
	// Bob's machines do not message it.
	if err := send(desk, "do this for me"); code(err) != "forbidden" {
		t.Fatalf("a message from Bob's machine: %v, want it refused", err)
	}
}

func TestAPersonalChiefIsItsPersonsToChange(t *testing.T) {
	o := staffedOrg(t)
	_, desk := o.people(t)
	o.create(t, o.c, chief.Settings{Name: "ada", Personal: true})
	ctx := context.Background()
	if err := desk.Post(ctx, "chief/edit", chief.Settings{Name: "ada", People: "org"}, nil); code(err) != "forbidden" {
		t.Fatalf("Bob changing Ada's chief: %v, want it refused", err)
	}
	if err := desk.Post(ctx, "chief/remove", map[string]string{"name": "ada"}, nil); code(err) != "forbidden" {
		t.Fatalf("Bob removing Ada's chief: %v, want it refused", err)
	}
	// A machine the org knows no person for makes no personal chief.
	nobody := o.join(&fakeMachine{name: "kiosk"})
	if err := nobody.Post(ctx, "chief/create", chief.Settings{Name: "kiosk", Personal: true, Key: "sk-ant-right"}, nil); code(err) != "forbidden" {
		t.Fatalf("a personal chief from a machine with no person: %v, want it refused", err)
	}
}

// fakeE2B serves E2B's control plane and every sandbox's envd: each command it runs says what it ran
// and on which sandbox.
type fakeE2B struct {
	mu      sync.Mutex
	made    int
	killed  []string
	connect int
}

func (f *fakeE2B) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == "POST" && r.URL.Path == "/v2/sandboxes":
		f.made++
		fmt.Fprintf(w, `{"sandboxID":"sbx%d","envdAccessToken":"tok"}`, f.made)
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/connect"):
		id := strings.Split(r.URL.Path, "/")[3]
		if slices.Contains(f.killed, id) {
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			return
		}
		f.connect++
		fmt.Fprintf(w, `{"sandboxID":%q,"envdAccessToken":"tok"}`, id)
	case r.Method == "DELETE":
		f.killed = append(f.killed, strings.Split(r.URL.Path, "/")[2])
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/process.Process/Start":
		body, _ := io.ReadAll(r.Body)
		var start struct {
			Process struct{ Args []string } `json:"process"`
		}
		_ = json.Unmarshal(body[5:], &start)
		ran := start.Process.Args[len(start.Process.Args)-1]
		w.Header().Set("Content-Type", "application/connect+json")
		frame := func(flags byte, v any) {
			b, _ := json.Marshal(v)
			head := []byte{flags, 0, 0, 0, 0}
			binary.BigEndian.PutUint32(head[1:], uint32(len(b)))
			_, _ = w.Write(append(head, b...))
		}
		frame(0, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 7}}})
		frame(0, map[string]any{"event": map[string]any{"data": map[string]any{"stdout": []byte("ran " + ran + " on " + r.Header.Get("E2b-Sandbox-Id") + "\n")}}})
		frame(0, map[string]any{"event": map[string]any{"end": map[string]any{"exited": true}}})
		frame(2, map[string]any{})
	default:
		http.NotFound(w, r)
	}
}

func TestAChiefsComputerIsItsOwnSandboxKeptBetweenMessagesAndThrownAwayWithIt(t *testing.T) {
	e2b := &fakeE2B{}
	srv := httptest.NewServer(e2b)
	t.Cleanup(srv.Close)
	to, _ := url.Parse(srv.URL)
	ext := newChief(t, t.TempDir())
	ext.Sandbox = &sandbox.E2B{Key: "e2b-server-key", API: srv.URL, HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		// Every sandbox's envd is the fake too.
		r.URL.Scheme, r.URL.Host = to.Scheme, to.Host
		return http.DefaultTransport.RoundTrip(r)
	})}}
	o := staffedOrg(t, ext)
	front := o.ops(t)
	ctx := context.Background()
	for _, text := range []string{"run: echo one", "run: echo two"} {
		if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "both commands to run", func() bool {
		res, err := o.c.Read(ctx, front, pool.ReadOptions{})
		return err == nil && slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "ran echo two on sbx1") })
	})
	if got := said(t, o.c, front, "tool bash:"); !strings.Contains(got, "exit code 0") {
		t.Fatalf("the command said %q, want its output and exit code", got)
	}
	e2b.mu.Lock()
	made := e2b.made
	e2b.mu.Unlock()
	if made != 1 {
		t.Fatalf("made %d sandboxes for two commands, want one kept between them", made)
	}
	// Without a computer, it has no shell, and the one it had is thrown away.
	if err := o.c.Post(ctx, "chief/edit", chief.Settings{Name: "ops", Sandbox: new(bool)}, nil); err != nil {
		t.Fatal(err)
	}
	e2b.mu.Lock()
	killed := slices.Clone(e2b.killed)
	e2b.mu.Unlock()
	if !slices.Contains(killed, "sbx1") {
		t.Fatalf("taking its computer away left the sandbox; killed %v", killed)
	}
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: "run: echo three"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the command without a computer", func() bool {
		res, err := o.c.Read(ctx, front, pool.ReadOptions{})
		return err == nil && slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return e.Text == "tool bash: no such tool" })
	})
	// Given one again, it gets a new one, which goes with it when it is removed.
	on := true
	if err := o.c.Post(ctx, "chief/edit", chief.Settings{Name: "ops", Sandbox: &on}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: front}, Text: "run: echo four"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the command on a new computer", func() bool {
		res, err := o.c.Read(ctx, front, pool.ReadOptions{})
		return err == nil && slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, "ran echo four on sbx2") })
	})
	if err := o.c.Post(ctx, "chief/remove", map[string]string{"name": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	e2b.mu.Lock()
	defer e2b.mu.Unlock()
	if !slices.Contains(e2b.killed, "sbx2") {
		t.Fatalf("removing the chief left its sandbox; killed %v", e2b.killed)
	}
}

func TestMakingAChiefTriesTheModelAndKeepsTheKeySealed(t *testing.T) {
	o := staffedOrg(t)
	ctx := context.Background()
	err := o.c.Post(ctx, "chief/create", chief.Settings{Name: "ops", Key: "sk-ant-wrong"}, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid x-api-key") {
		t.Fatalf("a key its provider refuses made a chief, or did not say why: %v", err)
	}
	var l chief.List
	if err := o.c.Post(ctx, "chief/list", struct{}{}, &l); err != nil || len(l.Chiefs) != 0 {
		t.Fatalf("after a refused key the org has chiefs: %+v %v", l, err)
	}
	// With no key, and none of the server's, the org is asked for one.
	if err := o.c.Post(ctx, "chief/create", chief.Settings{Name: "ops"}, nil); code(err) != "key_required" {
		t.Fatalf("making one with no key anywhere: %v, want key_required", err)
	}
	o.ops(t)
	var saved string
	if err := o.server.store.db.QueryRow(`SELECT data FROM extension_state WHERE name = 'chief' AND org = 'acme'`).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(saved, "sk-ant-right") {
		t.Fatal("the org's model key is stored in the clear")
	}
}

// staff makes a chief of staff on a plain org, from c, and returns its agent ID.
func staff(t *testing.T, c pool.Client) string {
	t.Helper()
	var st chief.Status
	if err := c.Post(context.Background(), "chief/create", chief.Settings{Name: "ops", Key: "sk-ant-right"}, &st); err != nil {
		t.Fatal(err)
	}
	return st.Agent
}

func TestTheChiefKeepsItsConversationOnAnotherServer(t *testing.T) {
	store := testStore(t)
	first := newOrgOn(t, store, newChief(t, t.TempDir()))
	c := first.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	agent := staff(t, c)
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "remember the launch is Friday"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the chief to finish the message", func() bool { return handledOnce(c, agent, "remember the launch is Friday") && waiting(c) == 0 })
	first.stop()

	// Another server, with a disk of its own, takes the chief over.
	second := newOrgOn(t, store, newChief(t, t.TempDir()))
	c.Server = second.srv.URL
	waitFor(t, "the conversation on the second server", func() bool { return handledOnce(c, agent, "remember the launch is Friday") })
}

// waiting is how many messages the org's chief has not finished with.
func waiting(c pool.Client) int {
	var l chief.List
	if c.Post(context.Background(), "chief/list", struct{}{}, &l) != nil || len(l.Chiefs) == 0 {
		return -1
	}
	return l.Chiefs[0].Waiting
}

// handledOnce reports whether the chief's transcript holds a message once, and its answer.
func handledOnce(c pool.Client, agent, text string) bool {
	res, err := c.Read(context.Background(), agent, pool.ReadOptions{})
	if err != nil {
		return false
	}
	asked, answered := 0, false
	for _, e := range res.Entries {
		if e.Type == "user" && strings.HasSuffix(e.Text, "\n\n"+text) {
			asked++
		}
		answered = answered || e.Text == "handled: "+text
	}
	return asked == 1 && answered
}

func TestAMessageAServerStoppedInTheMiddleOfIsCarriedOnByTheNext(t *testing.T) {
	store := testStore(t)
	dir := t.TempDir()
	first := newOrgOn(t, store, newChief(t, dir))
	c := first.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	agent := staff(t, c)
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "stall once"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the host to be in the middle of the message", func() bool {
		_, err := os.Stat(filepath.Join(dir, "acme", "ops", "stalled"))
		return err == nil
	})
	first.stop()

	// The next server has a disk of its own: what the first had committed of the message comes with
	// the storage, so the message is carried on with, not begun again.
	second := newOrgOn(t, store, newChief(t, t.TempDir()))
	c.Server = second.srv.URL
	waitFor(t, "the next server to finish the message", func() bool { return handledOnce(c, agent, "stall once") })
}

func TestAHostThatDiesInTheMiddleOfAMessageIsStartedAgainAndFinishesIt(t *testing.T) {
	o := newOrg(t, newChief(t, t.TempDir()))
	c := o.join(&fakeMachine{name: "laptop"})
	agent := staff(t, c)
	if _, err := c.Send(context.Background(), pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "die once"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a new host to finish the message", func() bool { return handledOnce(c, agent, "die once") })
}

func TestAMessageWhoseHostAndDiskAreLostInTheMiddleOfItIsCarriedOnFromTheDatabase(t *testing.T) {
	o := newOrg(t, newChief(t, t.TempDir()))
	c := o.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	agent := staff(t, c)
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "earlier"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first message to be finished", func() bool { return handledOnce(c, agent, "earlier") })
	if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "lose the disk once"}); err != nil {
		t.Fatal(err)
	}
	// No copy was saved since the message came, and the file is gone: the commits the server kept are
	// all the next host has of it, on top of the copy saved after the message before.
	waitFor(t, "a new host to finish the message", func() bool {
		return handledOnce(c, agent, "lose the disk once") && handledOnce(c, agent, "earlier")
	})
}

func TestAServerAtItsLimitOfHostsGivesAnIdleChiefsPlaceToTheNext(t *testing.T) {
	ext := newChief(t, t.TempDir())
	ext.Max = 1
	o := newOrg(t, ext)
	c := o.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	answered := func(name, text string) {
		t.Helper()
		var st chief.Status
		if err := c.Post(ctx, "chief/create", chief.Settings{Name: name, Key: "sk-ant-right"}, &st); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: st.Agent}, Text: text}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, name+" to finish its message", func() bool { return handledOnce(c, st.Agent, text) })
	}
	// The first chief's host stays up, idle, after its message; the second chief's message needs its place.
	answered("ops", "first")
	answered("releases", "second")
}

func TestAHostedMachinesCredentialEndsWithItsHosting(t *testing.T) {
	o := newOrg(t)
	ctx, stop := context.WithCancel(context.Background())
	name := chief.Machine("ops")
	h, err := o.server.hostMachine(ctx, "acme", name, &fakeMachine{name: name})
	if err != nil {
		t.Fatal(err)
	}
	c := pool.Client{Membership: pool.Membership{Server: o.srv.URL, Org: "acme", Machine: name, Credential: h.Credential}}
	if _, err := c.List(context.Background(), pool.Selector{All: true}); err != nil {
		t.Fatalf("the hosted machine's own call was refused: %v", err)
	}
	stop()
	waitFor(t, "the credential to stop working", func() bool {
		_, err := c.List(context.Background(), pool.Selector{All: true})
		return err != nil
	})
}

func TestNoComputerJoinsUnderAChiefsName(t *testing.T) {
	o := newOrg(t)
	_, err := pool.Join(context.Background(), nil, o.srv.URL, o.token, chief.Machine("ops"))
	if err == nil || !strings.Contains(err.Error(), "kept for the org's chiefs of staff") {
		t.Fatalf("joining as %s: %v, want it refused as a chief's name", chief.Machine("ops"), err)
	}
}

// On a tailnet a machine's credential works only from its own device. A chief's machine is the
// server's own and has no device, and its host calls the server over loopback, where the tailnet
// vouches for nobody.
func TestOnATailnetTheHostedMachineReachesItsServerWithNoDevice(t *testing.T) {
	f := newTailnet(t)
	ada := f.start(adaLaptop, "acme", "ada-laptop")
	if code := f.lists(nil, ada); code != http.StatusUnauthorized {
		t.Fatalf("a machine's credential from no device: %d, want it refused", code)
	}
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	name := chief.Machine("ops")
	h, err := f.server.hostMachine(ctx, "acme", name, &fakeMachine{name: name})
	if err != nil {
		t.Fatal(err)
	}
	if code := f.lists(nil, pool.JoinResponse{Org: "acme", Machine: name, Credential: h.Credential}); code != http.StatusOK {
		t.Fatalf("the hosted machine's own call, from no device: %d", code)
	}
}

// Behind a load balancer, two servers share one database, and a chief runs on one of them.
func TestTwoServersRunOneChiefAndTheOtherTakesItOver(t *testing.T) {
	if os.Getenv("CONTEXT_DROP_TEST_POSTGRES") == "" {
		t.Skip("set CONTEXT_DROP_TEST_POSTGRES to run tests against Postgres")
	}
	addr := testDatabase(t)
	server := func() *org {
		st, err := OpenStore(addr)
		if err != nil {
			t.Fatal(err)
		}
		st.SetSealKey("token-key")
		t.Cleanup(func() { st.Close() })
		return newOrgOn(t, st, newChief(t, t.TempDir()))
	}
	a, b := server(), server()
	c := a.join(&fakeMachine{name: "laptop"})
	ctx := context.Background()
	agent := staff(t, c)
	hosts := func(o *org) bool {
		o.server.mu.Lock()
		defer o.server.mu.Unlock()
		return len(o.server.hosted) == 1
	}
	finished := func(c pool.Client, text string) func() bool {
		return func() bool { return handledOnce(c, agent, text) && waiting(c) == 0 }
	}
	waitFor(t, "one server to run the chief", func() bool { return hosts(a) != hosts(b) })
	// A message through either server reaches it where it runs.
	for _, via := range []*org{a, b} {
		text := "through " + via.srv.URL
		if _, err := on(c, via).Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: text}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the chief to finish a message sent "+text, finished(on(c, via), text))
	}
	if hosts(a) == hosts(b) {
		t.Fatalf("server a runs it: %v, server b runs it: %v; want exactly one", hosts(a), hosts(b))
	}
	// The server that ran it stops; the other takes it over, conversation and all.
	running, left := a, b
	if hosts(b) {
		running, left = b, a
	}
	running.stop()
	if _, err := on(c, left).Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "after the move"}); err != nil {
		// It may be mid-takeover: the message is sent once it is up.
		waitFor(t, "the other server to take the chief", func() bool {
			_, err := on(c, left).Send(ctx, pool.SendRequest{Target: pool.Selector{ID: agent}, Text: "after the move"})
			return err == nil
		})
	}
	waitFor(t, "the chief to finish a message on the other server", finished(on(c, left), "after the move"))
	if !finished(on(c, left), "through "+a.srv.URL)() {
		t.Fatal("the chief lost its conversation when it moved")
	}
}
