package orgserver

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// console opens the org's console as a machine, the way `cdrop web` does.
func (o *org) console(c agentapi.Client) *browser {
	o.t.Helper()
	link, err := c.WebLogin(context.Background())
	if err != nil {
		o.t.Fatal(err)
	}
	b := newBrowser(o.t, o.srv.URL)
	if code := b.call("POST", "session", true, map[string]string{"token": strings.TrimPrefix(link, o.srv.URL+"/#login=")}, nil); code != http.StatusOK {
		o.t.Fatalf("sign-in: %d", code)
	}
	return b
}

type conversationsPage struct {
	Seen          string            `json:"seen"`
	Latest        string            `json:"latest"`
	Total         int               `json:"total"`
	Unchanged     bool              `json:"unchanged"`
	Status        map[string]string `json:"status"`
	Conversations []Conversation    `json:"conversations"`
}

type messagesPage struct {
	Messages     []Message     `json:"messages"`
	Conversation *Conversation `json:"conversation"`
	Older        bool          `json:"older"`
	Newer        bool          `json:"newer"`
}

// messagesOrg is an org with two machines and three agents, and a console open on it.
func messagesOrg(t *testing.T) (o *org, laptop, devbox agentapi.Client, b *browser) {
	t.Helper()
	o = newOrg(t)
	named := agent("laptop", "cc-00000001", "/work/app", "main", "", "")
	named.Name = "lead"
	laptop = o.join(&fakeMachine{name: "laptop", agents: []agentapi.Agent{named, agent("laptop", "cc-00000002", "/work/app", "main", "", "")}})
	worker := agent("devbox", "cx-00000003", "/work/api", "main", "", "")
	worker.Kind = "codex"
	devbox = o.join(&fakeMachine{name: "devbox", agents: []agentapi.Agent{worker}})
	waitFor(t, "both machines to report", func() bool { l, _ := devbox.List(context.Background(), agentapi.Selector{}); return len(l) == 3 })
	return o, laptop, devbox, o.console(laptop)
}

func TestTheConsoleShowsWhatAgentsSaidToEachOther(t *testing.T) {
	o, laptop, devbox, b := messagesOrg(t)
	ctx := context.Background()

	// A person at a terminal, with no agent named, is not an agent talking to an agent.
	if _, err := laptop.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: "devbox/cx-00000003"}, Text: "from a person"}); err != nil {
		t.Fatal(err)
	}
	var list conversationsPage
	if code := b.call("GET", "conversations", true, nil, &list); code != http.StatusOK || list.Total != 0 || len(list.Conversations) != 0 {
		t.Fatalf("after a person's message: %d %+v", code, list)
	}

	// The lead asks the worker to do something, the worker answers, and the lead asks about it.
	if _, err := laptop.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: "devbox/cx-00000003"}, Text: "rebase on main", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if _, err := devbox.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: "laptop/cc-00000001"}, Text: "Rebased, with one conflict in the PARSER", Agent: "cx-00000003"}); err != nil {
		t.Fatal(err)
	}
	if _, err := laptop.Ask(ctx, agentapi.AskRequest{ID: "devbox/cx-00000003", Question: "which file conflicted?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	// A message to an agent that is not there is kept as not delivered.
	if _, err := devbox.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: "gone/cc-00000009"}, Text: "anyone?", Agent: "cx-00000003"}); code(err) != "offline" {
		t.Fatalf("send to a machine that is not there: %v", err)
	}
	// One message to everyone on the laptop is kept once for each agent it went to.
	res, err := devbox.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{Machine: "laptop"}, Text: "standup in five", Agent: "cx-00000003"})
	if err != nil || len(res.Results) != 2 {
		t.Fatalf("group send: %+v %v", res, err)
	}

	b.call("GET", "conversations", true, nil, &list)
	if list.Total != 6 || len(list.Conversations) != 3 || list.Latest == "" {
		t.Fatalf("conversations = %+v", list)
	}
	// Nothing newer: the console is told so, and sends nothing else.
	var again conversationsPage
	if b.call("GET", "conversations?since="+url.QueryEscape(list.Seen), true, nil, &again); !again.Unchanged || again.Conversations != nil || again.Status["devbox/cx-00000003"] != "idle" {
		t.Fatalf("a second look = %+v", again)
	}
	var main Conversation
	for _, c := range list.Conversations {
		if c.ID == conversationID("laptop/cc-00000001", "devbox/cx-00000003") {
			main = c
		}
	}
	// Whoever spoke first comes first, each named as its machine reported it then.
	if main.Count != 4 || main.A.ID != "laptop/cc-00000001" || main.A.Name != "lead" || main.A.Kind != "claude" || main.B.Kind != "codex" ||
		main.Last.Text != "standup in five" || main.Last.BatchSize != 2 || main.Last.Batch == "" {
		t.Fatalf("the lead's conversation with the worker = %+v", main)
	}

	var page messagesPage
	if code := b.call("GET", "messages?conv="+main.ID, true, nil, &page); code != http.StatusOK || len(page.Messages) != 4 || page.Older {
		t.Fatalf("messages: %d %+v", code, page)
	}
	// Opening a conversation returns it too, for one too old to be in the list; one that is not there has none.
	if page.Conversation == nil || page.Conversation.ID != main.ID || page.Conversation.Count != 4 || page.Conversation.A.Name != "lead" {
		t.Fatalf("the opened conversation = %+v", page.Conversation)
	}
	var none messagesPage
	if b.call("GET", "messages?conv=0000000000000000", true, nil, &none); none.Conversation != nil || len(none.Messages) != 0 {
		t.Fatalf("a conversation that is not there = %+v", none)
	}
	first, question := page.Messages[0], page.Messages[2]
	if first.Text != "rebase on main" || first.From.ID != "laptop/cc-00000001" || first.Via != "fake" || first.Error != nil || first.Kind != "send" {
		t.Fatalf("the first message = %+v", first)
	}
	if question.Kind != "ask" || question.Answer != "a copy of cx-00000003 says: which file conflicted?" || question.Pending || question.AnswerAt == 0 {
		t.Fatalf("the question = %+v", question)
	}
	// Reading on from a message returns what came after it, and back from it what came before.
	var after, before messagesPage
	b.call("GET", "messages?conv="+main.ID+"&after="+first.ID, true, nil, &after)
	b.call("GET", "messages?conv="+main.ID+"&before="+question.ID, true, nil, &before)
	if len(after.Messages) != 3 || after.Messages[0].ID != page.Messages[1].ID || len(before.Messages) != 2 || before.Messages[1].ID != page.Messages[1].ID ||
		after.Conversation != nil || before.Conversation != nil {
		t.Fatalf("after = %+v, before = %+v", after.Messages, before.Messages)
	}
	// Every conversation at once, oldest first, with the one that was not delivered.
	var all messagesPage
	b.call("GET", "messages", true, nil, &all)
	if len(all.Messages) != 6 || all.Messages[3].Error == nil || all.Messages[3].Error.Code != "offline" || all.Messages[3].To.Kind != "claude" {
		t.Fatalf("every message = %+v", all.Messages)
	}
	var batch messagesPage
	b.call("GET", "messages/batches/"+main.Last.Batch, true, nil, &batch)
	if len(batch.Messages) != 2 || batch.Messages[0].Text != "" || batch.Messages[0].To.ID == batch.Messages[1].To.ID {
		t.Fatalf("who the group send went to = %+v", batch.Messages)
	}

	// Search finds a message by what it says, whatever its case, and by who sent it.
	var found messagesPage
	if b.call("GET", "messages/search?q=parser", true, nil, &found); len(found.Messages) != 1 || !strings.Contains(found.Messages[0].Text, "one conflict in the PARSER") {
		t.Fatalf("search for parser = %+v", found.Messages)
	}
	if b.call("GET", "messages/search?q="+url.QueryEscape("100%_"), true, nil, &found); len(found.Messages) != 0 {
		t.Fatalf("search for wildcards = %+v", found.Messages)
	}
	if b.call("GET", "messages/search?q=lead", true, nil, &found); len(found.Messages) != 4 {
		t.Fatalf("search for the lead = %d messages", len(found.Messages))
	}
	other := conversationID("laptop/cc-00000002", "devbox/cx-00000003")
	if b.call("GET", "messages/search?q=parser&conv="+main.ID, true, nil, &found); len(found.Messages) != 1 || found.Messages[0].Conv != main.ID {
		t.Fatalf("search the conversation containing the match = %+v", found.Messages)
	}
	if b.call("GET", "messages/search?q=parser&conv="+other, true, nil, &found); len(found.Messages) != 0 {
		t.Fatalf("search a different conversation = %+v", found.Messages)
	}

	// Another org's console sees none of it, and neither does anyone signed out.
	if code := newBrowser(t, o.srv.URL).call("GET", "conversations", true, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d", code)
	}

	// A long message comes cut in a page, and whole when asked for by itself.
	long := strings.Repeat("a long report. ", 2000)
	if _, err := laptop.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: "devbox/cx-00000003"}, Text: long, Agent: "cc-00000002"}); err != nil {
		t.Fatal(err)
	}
	b.call("GET", "messages?after="+all.Messages[5].ID, true, nil, &after)
	if len(after.Messages) != 1 || !after.Messages[0].Cut || len(after.Messages[0].Text) != textShown {
		t.Fatalf("a long message in a page = %+v", after.Messages)
	}
	var whole Message
	if code := b.call("GET", "messages/"+after.Messages[0].ID, true, nil, &whole); code != http.StatusOK || whole.Text != long || whole.Cut {
		t.Fatalf("the whole message: %d, %d characters", code, len(whole.Text))
	}

	// Messages go after MessagesKept, and with the org.
	if _, err := o.server.store.db.Exec(`UPDATE messages SET at = ? WHERE id = ?`, time.Now().Add(-DefaultMessagesKept-time.Hour).UnixMilli(), first.ID); err != nil {
		t.Fatal(err)
	}
	if err := o.server.store.sweepMessages(o.server.MessagesKept); err != nil {
		t.Fatal(err)
	}
	if b.call("GET", "conversations", true, nil, &list); list.Total != 6 {
		t.Fatalf("after the sweep: %d messages", list.Total)
	}
	if _, err := o.server.store.DeleteOrg("acme"); err != nil {
		t.Fatal(err)
	}
	if _, total, _, _ := o.server.store.LatestMessage("acme", ""); total != 0 {
		t.Fatalf("a deleted org kept %d messages", total)
	}
}

// kept keeps a message, and returns its ID.
func kept(t *testing.T, s *Server, org string, m Message) string {
	t.Helper()
	id, err := s.keepMessage(org, m)
	if err != nil || id == "" {
		t.Fatalf("keeping %+v: %q, %v", m, id, err)
	}
	return id
}

func TestAQuestionShowsWhileItIsBeingAnswered(t *testing.T) {
	o, _, _, b := messagesOrg(t)
	describe := o.server.members("acme")
	id := kept(t, o.server, "acme", Message{Kind: kindAsk, From: describe("laptop/cc-00000001"), To: describe("devbox/cx-00000003"), Text: "what is left?"})
	message := func(id string) (m Message) {
		t.Helper()
		if code := b.call("GET", "messages/"+id, true, nil, &m); code != http.StatusOK {
			t.Fatalf("message %s: %d", id, code)
		}
		return m
	}
	if m := message(id); !m.Pending || m.Answer != "" {
		t.Fatalf("a question being answered = %+v", m)
	}
	_, _, before, _ := o.server.store.LatestMessage("acme", "")
	o.server.answerMessage("acme", id, "", agentapi.Errorf("forbidden", "devbox does not accept messages"))
	// An answer is news to a console that already has the question.
	if _, _, after, _ := o.server.store.LatestMessage("acme", ""); after == before {
		t.Fatalf("an answer did not change what the console has seen: %s", after)
	}
	if m := message(id); m.Pending || m.Error == nil || m.Error.Code != "forbidden" {
		t.Fatalf("a refused question = %+v", m)
	}
	// One nobody answered, as when the server stopped, is no longer waiting once an answer cannot come.
	id = kept(t, o.server, "acme", Message{Kind: kindAsk, From: describe("laptop/cc-00000001"), To: describe("devbox/cx-00000003"), Text: "still there?"})
	_, _, waiting, _ := o.server.store.LatestMessage("acme", "")
	if _, err := o.server.store.db.Exec(`UPDATE messages SET at = ? WHERE id = ?`, time.Now().Add(-agentapi.AskWait-2*time.Minute).UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	if m := message(id); m.Pending {
		t.Fatalf("a question from long ago = %+v", m)
	}
	// That too is news to a console still showing it as being answered.
	if _, _, gaveUp, _ := o.server.store.LatestMessage("acme", ""); gaveUp == waiting {
		t.Fatalf("a question that stopped waiting did not change what the console has seen: %s", gaveUp)
	}
}

func TestAMachineReportsWhatItsAgentsSaidToEachOther(t *testing.T) {
	_, laptop, devbox, b := messagesOrg(t)
	ctx := context.Background()
	report := agentapi.SentReport{Agent: "cc-00000001", Kind: "send", Text: "take the frontend", To: []agentapi.SendResult{{ID: "cc-00000002", Delivered: true, Via: "socket"}}}
	if err := laptop.ReportSent(ctx, report); err != nil {
		t.Fatal(err)
	}
	if err := laptop.ReportSent(ctx, agentapi.SentReport{Agent: "cc-00000002", Kind: "ask", Text: "which port?", Answer: "8080",
		To: []agentapi.SendResult{{ID: "cc-00000001"}}}); err != nil {
		t.Fatal(err)
	}
	// A machine speaks only for its own agents: the same report from the devbox is about the devbox's.
	if err := devbox.ReportSent(ctx, report); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []agentapi.SentReport{
		{Agent: "laptop/cc-00000001", Kind: "send", Text: "x", To: report.To},
		{Agent: "cc-00000001", Kind: "reply", Text: "x", To: report.To},
		{Agent: "cc-00000001", Kind: "send", Text: " ", To: report.To},
		{Agent: "cc-00000001", Kind: "send", Text: "x"},
	} {
		if err := laptop.ReportSent(ctx, bad); code(err) != "bad_request" {
			t.Fatalf("report %+v: %v", bad, err)
		}
	}
	var all messagesPage
	b.call("GET", "messages", true, nil, &all)
	if len(all.Messages) != 3 {
		t.Fatalf("reported messages = %+v", all.Messages)
	}
	sent, asked, other := all.Messages[0], all.Messages[1], all.Messages[2]
	if sent.From.ID != "laptop/cc-00000001" || sent.To.ID != "laptop/cc-00000002" || sent.From.Name != "lead" || sent.Via != "socket" || sent.Conv != asked.Conv {
		t.Fatalf("the reported message = %+v", sent)
	}
	if asked.Kind != "ask" || asked.Answer != "8080" || asked.Pending {
		t.Fatalf("the reported question = %+v", asked)
	}
	if other.From.ID != "devbox/cc-00000001" || other.To.ID != "devbox/cc-00000002" || other.Conv == sent.Conv {
		t.Fatalf("the devbox's report = %+v", other)
	}
}

func TestAServerCanKeepNoMessages(t *testing.T) {
	o, laptop, _, b := messagesOrg(t)
	o.server.MessagesKept = 0
	ctx := context.Background()
	if _, err := laptop.Send(ctx, agentapi.SendRequest{Target: agentapi.Selector{ID: "devbox/cx-00000003"}, Text: "rebase on main", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if _, err := laptop.Ask(ctx, agentapi.AskRequest{ID: "devbox/cx-00000003", Question: "done?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	if err := laptop.ReportSent(ctx, agentapi.SentReport{Agent: "cc-00000001", Kind: "send", Text: "hi", To: []agentapi.SendResult{{ID: "cc-00000002"}}}); err != nil {
		t.Fatal(err)
	}
	var list conversationsPage
	if b.call("GET", "conversations", true, nil, &list); list.Total != 0 {
		t.Fatalf("a server that keeps none kept %d", list.Total)
	}
	var st webState
	if b.call("GET", "state", true, nil, &st); st.MessageDays != 0 {
		t.Fatalf("message days = %d", st.MessageDays)
	}
}

func TestUpgradeSharedAgentChat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.db")
	open := func() *Store {
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	if err := s.db.Migrate(`
 CREATE TABLE chat_messages AS SELECT 'old' AS id, 'lab' AS org, 'pair' AS conv, 123 AS at,
 'ask' AS kind, 'desk/cc-00000001' AS sender, 'Lead' AS sender_name, 'claude' AS sender_kind, '' AS sender_main,
 'desk/cx-00000002' AS recipient, 'Build' AS recipient_name, 'codex' AS recipient_kind, '' AS recipient_main,
 'Ready?' AS body, 'Yes' AS answer, 456 AS answer_at, '' AS batch, 0 AS batch_size, '' AS via, '' AS error_code,
 '' AS error, '' AS receipt, 0 AS read_at`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for range 2 {
		s = open()
		m, err := s.Message("lab", "", "old")
		if err != nil || m.Conv != "pair" || m.Text != "Ready?" || m.Answer != "Yes" || m.Human {
			t.Fatalf("upgraded message: %+v %v", m, err)
		}
		for _, reader := range []string{webPrefix + "u_ada", keyPrefix + "app"} {
			if _, err := s.Message("lab", reader, "old"); err == nil {
				t.Fatalf("unexpected inbox access for %s", reader)
			}
		}
		s.Close()
	}
}
