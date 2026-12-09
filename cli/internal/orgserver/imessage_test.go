package orgserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/imessage"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

const (
	linqLine  = "+12025550100"
	linqAda   = "+14155550101" // allowed for the laptop's agent
	linqBo    = "+14155550102" // allowed for the laptop's agent
	linqEve   = "+14155550199" // a stranger
	linqDM    = "8f392755-6865-4b18-880a-227f9d8b4501"
	linqGroup = "0c961e93-e7bf-4db2-bf7b-ea06826bca01"
)

// fakeLinq is the slice of Linq's Partner API the extension uses.
type fakeLinq struct {
	mu      sync.Mutex
	secret  string
	target  string
	deleted []string
	members map[string][]imessage.Handle // chat → who is in it
	chatErr int                          // a status GET /chats answers with, when set
	sends   []linqSend
	failN   int // the next sends that fail with a 503
	sendErr int // the status every send fails with, when set
	sendNo  int
}

type linqSend struct{ Chat, Text, Key string }

func (f *fakeLinq) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer linq-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == "GET" && r.URL.Path == "/phone_numbers":
		_ = json.NewEncoder(w).Encode(map[string]any{"phone_numbers": []any{map[string]any{"id": "pn-1", "phone_number": linqLine, "line_type": "iMessage"}}})
	case r.Method == "POST" && r.URL.Path == "/webhook-subscriptions":
		var in struct {
			TargetURL string   `json:"target_url"`
			Events    []string `json:"subscribed_events"`
			Phones    []string `json:"phone_numbers"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if len(in.Events) != 1 || in.Events[0] != "message.received" || len(in.Phones) != 1 || in.Phones[0] != linqLine {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.target, f.secret = in.TargetURL, "whsec_"+base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "sub-1", "signing_secret": f.secret})
	case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/webhook-subscriptions/"):
		f.deleted = append(f.deleted, strings.TrimPrefix(r.URL.Path, "/webhook-subscriptions/"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/chats/"):
		if f.chatErr != 0 {
			w.WriteHeader(f.chatErr)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/chats/")
		_ = json.NewEncoder(w).Encode(imessage.Chat{ID: id, IsGroup: true, Handles: f.members[id]})
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/messages"):
		var in struct {
			Message struct {
				Parts []struct{ Value string } `json:"parts"`
			} `json:"message"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		key := r.Header.Get("Idempotency-Key")
		chat := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/chats/"), "/messages")
		if f.sendErr != 0 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(f.sendErr)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"status": f.sendErr, "code": 2024}})
			return
		}
		f.sends = append(f.sends, linqSend{Chat: chat, Text: in.Message.Parts[0].Value, Key: key})
		if f.failN > 0 {
			f.failN--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		f.sendNo++
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"chat_id": chat, "message": map[string]any{"id": fmt.Sprintf("sent-%d", f.sendNo)}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeLinq) sent() []linqSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]linqSend(nil), f.sends...)
}

func (f *fakeLinq) set(fn func(f *fakeLinq)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// linqOrg is an org connected to a fake Linq line, with Ada and Bo allowed for the laptop's agent.
type linqOrg struct {
	*org
	linq   *fakeLinq
	laptop *fakeMachine
	c      pool.Client
	now    atomic.Int64 // the extension's clock, in Unix seconds
	events atomic.Int64
}

func newLinqOrg(t *testing.T, more ...extensions.Extension) *linqOrg {
	t.Helper()
	l := &linqOrg{linq: &fakeLinq{members: map[string][]imessage.Handle{}}}
	l.now.Store(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).Unix())
	api := httptest.NewServer(l.linq)
	t.Cleanup(api.Close)
	l.org = newOrg(t, append([]extensions.Extension{&imessage.Ext{API: api.URL, Now: func() time.Time { return time.Unix(l.now.Load(), 0) }}}, more...)...)
	l.laptop = &fakeMachine{name: "laptop", agents: []pool.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	l.c = l.join(l.laptop)
	waitFor(t, "the laptop's agents", func() bool { return len(l.server.agents("acme")) == 1 })
	var out struct{ Line string }
	if err := l.c.Post(context.Background(), "imessage/connect", imessage.ConnectRequest{Token: "linq-token", Line: "+1 (202) 555-0100"}, &out); err != nil || out.Line != linqLine {
		t.Fatalf("connect: %v %q", err, out.Line)
	}
	if !strings.Contains(l.linq.target, "?version="+imessage.WebhookVersion) {
		t.Fatalf("subscribed %q", l.linq.target)
	}
	l.allow(t, linqAda, "Ada")
	l.allow(t, linqBo, "Bo")
	return l
}

func (l *linqOrg) allow(t *testing.T, handle, name string) {
	t.Helper()
	if err := l.c.Post(context.Background(), "imessage/contacts", imessage.BindRequest{Op: "allow", Handle: handle, Name: name, Agent: "cc-00000001"}, nil); err != nil {
		t.Fatal(err)
	}
}

func (l *linqOrg) tick(d time.Duration) { l.now.Add(int64(d / time.Second)) }

// hook is where Linq posts the line's webhooks, on the test server.
func (l *linqOrg) hook() string {
	u, _ := url.Parse(l.linq.target)
	return l.srv.URL + u.Path
}

// post sends a webhook as Linq would, signed with secret at the extension's time (shifted by skew),
// and returns the status.
func (l *linqOrg) post(t *testing.T, to, secret, id string, skew time.Duration, body []byte) int {
	t.Helper()
	req, _ := http.NewRequest("POST", to, bytes.NewReader(body))
	if secret != "" {
		for k, v := range imessage.Sign(secret, "msg_"+id, time.Unix(l.now.Load(), 0).Add(skew), body) {
			req.Header[k] = v
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

type linqMsg struct {
	chat, from, text, replyTo, eventID string
	group, mention, outbound           bool
}

func (l *linqOrg) event(m linqMsg) (id string, body []byte) {
	id = m.eventID
	if id == "" {
		id = fmt.Sprintf("ev-%d", l.events.Add(1))
	}
	part := map[string]any{"type": "text", "value": m.text}
	if m.mention {
		part["mentions"] = []any{map[string]any{"handle": linqLine, "is_me": true, "range": []int{0, 4}}}
	}
	dir := "inbound"
	if m.outbound {
		dir = "outbound"
	}
	data := map[string]any{
		"id":            "msg-" + id,
		"direction":     dir,
		"chat":          map[string]any{"id": m.chat, "is_group": m.group, "owner_handle": map[string]any{"handle": linqLine, "is_me": true}},
		"sender_handle": map[string]any{"handle": m.from, "is_me": m.outbound},
		"parts":         []any{part, map[string]any{"type": "media", "url": "https://cdn.example/x.jpg"}},
	}
	if m.replyTo != "" {
		data["reply_to"] = map[string]any{"message_id": m.replyTo, "part_index": 0}
	}
	body, _ = json.Marshal(map[string]any{"api_version": "v3", "webhook_version": imessage.WebhookVersion, "event_type": "message.received",
		"event_id": id, "created_at": "2026-12-08T12:00:00Z", "partner_id": "p", "data": data})
	return id, body
}

// say delivers a signed message.received and returns the status.
func (l *linqOrg) say(t *testing.T, m linqMsg) int {
	t.Helper()
	id, body := l.event(m)
	return l.post(t, l.hook(), l.linq.secret, id, 0, body)
}

// heard waits for the agent to have n messages, and that it gets no more for a moment.
func (l *linqOrg) heard(t *testing.T, n int) []pool.LocalSend {
	t.Helper()
	waitFor(t, fmt.Sprintf("%d messages to reach the agent", n), func() bool { return l.laptop.sentCount() >= n })
	time.Sleep(150 * time.Millisecond)
	l.laptop.mu.Lock()
	defer l.laptop.mu.Unlock()
	if len(l.laptop.sent) != n {
		t.Fatalf("the agent got %d messages, want %d: %+v", len(l.laptop.sent), n, l.laptop.sent)
	}
	return append([]pool.LocalSend(nil), l.laptop.sent...)
}

func (l *linqOrg) reply(chat, text string) error {
	_, err := l.c.Send(context.Background(), pool.SendRequest{To: imessage.Prefix + chat, Text: text, Agent: "cc-00000001"})
	return err
}

func TestIMessageAnAllowedPersonTalksWithTheirAgent(t *testing.T) {
	l := newLinqOrg(t)
	if err := l.reply(linqDM, "hi first"); err == nil || !strings.Contains(err.Error(), "only answer people who wrote") {
		t.Fatalf("a first message went out: %v", err)
	}
	if code := l.say(t, linqMsg{chat: linqDM, from: linqAda, text: "Is the deploy done?"}); code != http.StatusOK {
		t.Fatalf("webhook status %d", code)
	}
	got := l.heard(t, 1)[0]
	if got.From != "Ada on iMessage" || !strings.Contains(got.Text, "Is the deploy done?") || !strings.Contains(got.Text, "imessage:"+linqDM) ||
		!strings.Contains(got.Text, "1 attachment") || strings.Contains(got.Text, linqAda) {
		t.Fatalf("agent got %+v", got)
	}
	if err := l.reply(linqDM, "Yes, at 11:02."); err != nil {
		t.Fatal(err)
	}
	if s := l.linq.sent(); len(s) != 1 || s[0].Chat != linqDM || s[0].Text != "Yes, at 11:02." || s[0].Key == "" {
		t.Fatalf("Linq got %+v", s)
	}
	// Another agent, a person at a terminal, and a conversation nobody wrote in are all refused.
	if _, err := l.c.Send(context.Background(), pool.SendRequest{To: imessage.Prefix + linqDM, Text: "x"}); err == nil {
		t.Fatal("a send with no agent went out")
	}
	if err := l.reply("0c961e93-e7bf-4db2-bf7b-ea06826bca99", "x"); err == nil {
		t.Fatal("a send to another conversation went out")
	}
	// A day after Ada last wrote, the agent can no longer answer her.
	l.tick(25 * time.Hour)
	if err := l.reply(linqDM, "still there?"); err == nil {
		t.Fatal("a reply went out a day later")
	}
	if n := len(l.linq.sent()); n != 1 {
		t.Fatalf("Linq got %d sends", n)
	}
}

func TestIMessageWebhooksFailClosed(t *testing.T) {
	l := newLinqOrg(t)
	id, body := l.event(linqMsg{chat: linqDM, from: linqAda, text: "hi"})
	wrong := "whsec_" + base64.StdEncoding.EncodeToString([]byte("not the secret at all, not at all"))
	for name, code := range map[string]int{
		"unsigned":        l.post(t, l.hook(), "", id, 0, body),
		"wrong secret":    l.post(t, l.hook(), wrong, id, 0, body),
		"stale":           l.post(t, l.hook(), l.linq.secret, id, -6*time.Minute, body),
		"from the future": l.post(t, l.hook(), l.linq.secret, id, 6*time.Minute, body),
	} {
		if code != http.StatusUnauthorized {
			t.Errorf("%s: status %d", name, code)
		}
	}
	if code := l.post(t, l.srv.URL+"/v1/imessage/events/nosuchhook", l.linq.secret, id, 0, body); code != http.StatusNotFound {
		t.Errorf("unknown hook: status %d", code)
	}
	// None of those reached the agent; the same event, signed, does, and only once however often Linq retries it.
	for range 3 {
		if code := l.post(t, l.hook(), l.linq.secret, id, 0, body); code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
	}
	l.heard(t, 1)
}

func TestIMessageHearsOnlyAllowedPeopleAndNeverItself(t *testing.T) {
	l := newLinqOrg(t)
	l.say(t, linqMsg{chat: linqDM, from: linqEve, text: "who is this"})             // a stranger
	l.say(t, linqMsg{chat: linqDM, from: linqLine, text: "echo", outbound: true})   // the line's own message
	l.say(t, linqMsg{chat: linqDM, from: linqLine, text: "echo"})                   // the line, as a sender
	l.say(t, linqMsg{chat: linqGroup, from: linqAda, text: "hey all", group: true}) // an unbound group
	l.say(t, linqMsg{chat: linqGroup, from: linqAda, text: "@line", group: true, mention: true})
	l.heard(t, 0)
	if err := l.reply(linqDM, "hello?"); err == nil {
		t.Fatal("answered a stranger")
	}
	// The unbound group that @mentioned the line is listed for an owner, by its chat ID alone.
	var st imessage.Status
	if err := l.c.Post(context.Background(), "imessage/status", struct{}{}, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Pending) != 1 || st.Pending[0].Chat != linqGroup || len(st.Contacts) != 2 || strings.Contains(fmt.Sprint(st.Contacts), linqAda) {
		t.Fatalf("status %+v", st)
	}
}

func TestIMessageStopRevokeAndRateLimit(t *testing.T) {
	l := newLinqOrg(t)
	l.say(t, linqMsg{chat: linqDM, from: linqAda, text: "hi"})
	l.heard(t, 1)
	for i := range 5 {
		if err := l.reply(linqDM, fmt.Sprint("part ", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.reply(linqDM, "one too many"); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("sixth send in a minute: %v", err)
	}
	l.tick(2 * time.Minute)
	if err := l.reply(linqDM, "later"); err != nil {
		t.Fatal(err)
	}
	// STOP opts Ada out: it is not passed on, and the agent can't answer until she writes again.
	l.say(t, linqMsg{chat: linqDM, from: linqAda, text: " STOP "})
	l.heard(t, 1)
	if err := l.reply(linqDM, "bye"); err == nil {
		t.Fatal("answered after STOP")
	}
	l.say(t, linqMsg{chat: linqDM, from: linqAda, text: "back again"})
	l.heard(t, 2)
	// Once revoked, she reaches nobody, and nobody answers her.
	if err := l.c.Post(context.Background(), "imessage/contacts", imessage.BindRequest{Op: "revoke", Handle: linqAda}, nil); err != nil {
		t.Fatal(err)
	}
	if err := l.reply(linqDM, "x"); err == nil {
		t.Fatal("answered a revoked contact")
	}
	l.say(t, linqMsg{chat: linqDM, from: linqAda, text: "still there?"})
	l.heard(t, 2)
}

func TestIMessageSendRetriesOnceWithTheSameKeyAndExplainsRefusals(t *testing.T) {
	l := newLinqOrg(t)
	l.say(t, linqMsg{chat: linqDM, from: linqAda, text: "hi"})
	l.heard(t, 1)
	l.linq.set(func(f *fakeLinq) { f.failN = 1 })
	if err := l.reply(linqDM, "once"); err != nil {
		t.Fatal(err)
	}
	if s := l.linq.sent(); len(s) != 2 || s[0].Key != s[1].Key {
		t.Fatalf("Linq got %+v", s)
	}
	l.linq.set(func(f *fakeLinq) { f.sendErr = http.StatusForbidden })
	if err := l.reply(linqDM, "x"); err == nil || !strings.Contains(err.Error(), "opted out") {
		t.Fatalf("opted-out send: %v", err)
	}
	l.linq.set(func(f *fakeLinq) { f.sendErr = http.StatusTooManyRequests })
	if err := l.reply(linqDM, "x"); err == nil || !strings.Contains(err.Error(), "7s") {
		t.Fatalf("rate-limited send: %v", err)
	}
}

func TestIMessageGroupsHearOnlyWhatIsAddressedWhereEveryoneOptedIn(t *testing.T) {
	l := newLinqOrg(t)
	me := imessage.Handle{Handle: linqLine, IsMe: true, Status: "active"}
	ada, bo := imessage.Handle{Handle: linqAda, Status: "active"}, imessage.Handle{Handle: linqBo, Status: "active"}
	l.linq.set(func(f *fakeLinq) { f.members[linqGroup] = []imessage.Handle{me, ada, bo} })
	if err := l.c.Post(context.Background(), "imessage/groups", imessage.BindRequest{Op: "allow", Chat: linqGroup, Agent: "cc-00000001"}, nil); err != nil {
		t.Fatal(err)
	}
	// Bo is allowed but has never messaged the line: he has not opted in, so the group is not heard.
	l.say(t, linqMsg{chat: linqGroup, from: linqAda, text: "@line status?", group: true, mention: true})
	l.heard(t, 0)
	l.say(t, linqMsg{chat: "8f392755-6865-4b18-880a-227f9d8b4502", from: linqBo, text: "hi, Bo here"})
	l.say(t, linqMsg{chat: linqDM, from: linqAda, text: "hi, Ada here"})
	l.heard(t, 2)
	l.say(t, linqMsg{chat: linqGroup, from: linqAda, text: "@line status?", group: true, mention: true})
	got := l.heard(t, 3)[2]
	if !strings.Contains(got.Text, "group conversation") || !strings.Contains(got.Text, "mentioning you") || !strings.Contains(got.Text, "imessage:"+linqGroup) {
		t.Fatalf("agent got %+v", got)
	}
	// What nobody addressed to it is not heard: untagged reading is off.
	l.say(t, linqMsg{chat: linqGroup, from: linqBo, text: "lunch?", group: true})
	l.heard(t, 3)
	if err := l.reply(linqGroup, "All green."); err != nil {
		t.Fatal(err)
	}
	// A reply to the agent's own message is addressed to it.
	sent := l.linq.sent()
	l.say(t, linqMsg{chat: linqGroup, from: linqBo, text: "thanks!", group: true, replyTo: "sent-" + fmt.Sprint(len(sent))})
	l.heard(t, 4)
	// A stranger joins: nothing more is heard, and the agent can't answer there.
	l.linq.set(func(f *fakeLinq) {
		f.members[linqGroup] = []imessage.Handle{me, ada, bo, {Handle: linqEve, Status: "active"}}
	})
	l.say(t, linqMsg{chat: linqGroup, from: linqAda, text: "@line again", group: true, mention: true})
	l.heard(t, 4)
	if err := l.reply(linqGroup, "x"); err == nil {
		t.Fatal("answered a group with a stranger in it")
	}
	// A status Linq has not documented counts the stranger in, not out.
	l.linq.set(func(f *fakeLinq) {
		f.members[linqGroup] = []imessage.Handle{me, ada, bo, {Handle: linqEve, Status: "invited"}}
	})
	l.say(t, linqMsg{chat: linqGroup, from: linqAda, text: "@line again", group: true, mention: true})
	l.heard(t, 4)
	// Once the stranger has left, it is heard again; when Linq can't say who is in it, it is not.
	l.linq.set(func(f *fakeLinq) {
		f.members[linqGroup] = []imessage.Handle{me, ada, bo, {Handle: linqEve, Status: "left"}}
	})
	l.say(t, linqMsg{chat: linqGroup, from: linqAda, text: "@line ok now?", group: true, mention: true})
	l.heard(t, 5)
	l.linq.set(func(f *fakeLinq) { f.chatErr = http.StatusInternalServerError })
	l.say(t, linqMsg{chat: linqGroup, from: linqAda, text: "@line and now?", group: true, mention: true})
	l.heard(t, 5)
	// Unbound, the group is heard no more.
	l.linq.set(func(f *fakeLinq) { f.chatErr = 0 })
	if err := l.c.Post(context.Background(), "imessage/groups", imessage.BindRequest{Op: "revoke", Chat: linqGroup}, nil); err != nil {
		t.Fatal(err)
	}
	l.say(t, linqMsg{chat: linqGroup, from: linqAda, text: "@line hello?", group: true, mention: true})
	l.heard(t, 5)
	if err := l.reply(linqGroup, "x"); err == nil {
		t.Fatal("answered an unbound group")
	}
}

func TestIMessageDisconnectForgetsTheLine(t *testing.T) {
	l := newLinqOrg(t)
	hook := l.hook()
	if err := l.c.Post(context.Background(), "imessage/disconnect", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	if l.linq.deleted == nil || l.linq.deleted[0] != "sub-1" {
		t.Fatalf("deleted %v", l.linq.deleted)
	}
	id, body := l.event(linqMsg{chat: linqDM, from: linqAda, text: "hi"})
	if code := l.post(t, hook, l.linq.secret, id, 0, body); code != http.StatusNotFound {
		t.Fatalf("a webhook after disconnecting: %d", code)
	}
	var st imessage.Status
	if err := l.c.Post(context.Background(), "imessage/status", struct{}{}, &st); err != nil || st.Connected || len(st.Contacts) != 0 {
		t.Fatalf("status %+v %v", st, err)
	}
}

func TestIMessageAPersistentAgentAnswersWithItsTool(t *testing.T) {
	l := newLinqOrg(t, newAgents(t, ""))
	var st persistent.Status
	if err := l.c.Post(context.Background(), "agents/create", persistent.Settings{Name: "ops", Key: "sk-ant-right"}, &st); err != nil {
		t.Fatal(err)
	}
	const cara = "cara@example.com"
	if err := l.c.Post(context.Background(), "imessage/contacts", imessage.BindRequest{Op: "allow", Handle: "Cara@Example.com", Name: "Cara", Persistent: "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ops among the org's agents", func() bool {
		return slices.ContainsFunc(l.server.agents("acme"), func(a pool.Agent) bool { return a.ID == st.Agent && a.Status != pool.StatusOffline })
	})
	l.say(t, linqMsg{chat: linqDM, from: cara, text: "is staging up?"})
	if got := said(t, l.c, st.Agent, "tool message_imessage:"); strings.Contains(got, "refused") {
		t.Fatalf("ops said %q", got)
	}
	if s := l.linq.sent(); len(s) != 1 || s[0].Chat != linqDM || s[0].Text != "you said: is staging up?" {
		t.Fatalf("Linq got %+v", s)
	}
	// Ada is the laptop agent's contact, not ops's: her message goes to the laptop agent.
	l.say(t, linqMsg{chat: "8f392755-6865-4b18-880a-227f9d8b4503", from: linqAda, text: "hi"})
	l.heard(t, 1)
}
