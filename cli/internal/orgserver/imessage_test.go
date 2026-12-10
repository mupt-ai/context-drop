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
	l := &linqOrg{linq: &fakeLinq{}}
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
	l.say(t, linqMsg{chat: linqDM, from: linqEve, text: "who is this"})           // a stranger
	l.say(t, linqMsg{chat: linqDM, from: linqLine, text: "echo", outbound: true}) // the line's own message
	l.say(t, linqMsg{chat: linqDM, from: linqLine, text: "echo"})                 // the line, as a sender
	l.heard(t, 0)
	if err := l.reply(linqDM, "hello?"); err == nil {
		t.Fatal("answered a stranger")
	}
	var st imessage.Status
	if err := l.c.Post(context.Background(), "imessage/status", struct{}{}, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Contacts) != 2 || strings.Contains(fmt.Sprint(st.Contacts), linqAda) {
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
	// Sends Linq refuses were not sent, and cost none of the conversation's 5 a minute.
	l.linq.set(func(f *fakeLinq) { f.sendErr = http.StatusTooManyRequests })
	for range 5 {
		if err := l.reply(linqDM, "x"); err == nil || !strings.Contains(err.Error(), "7s") {
			t.Fatalf("rate-limited send: %v", err)
		}
	}
	l.linq.set(func(f *fakeLinq) { f.sendErr = 0 })
	if err := l.reply(linqDM, "after the limit"); err != nil {
		t.Fatalf("a reply after sends Linq rate limited: %v", err)
	}
	// Linq saying they opted out is a STOP: nothing more is tried until they write again.
	l.linq.set(func(f *fakeLinq) { f.sendErr = http.StatusForbidden })
	if err := l.reply(linqDM, "x"); err == nil || !strings.Contains(err.Error(), "opted out") {
		t.Fatalf("opted-out send: %v", err)
	}
	l.linq.set(func(f *fakeLinq) { f.sendErr = 0 })
	tried := len(l.linq.sent())
	if err := l.reply(linqDM, "still there?"); err == nil || len(l.linq.sent()) != tried {
		t.Fatalf("a reply after Linq said they opted out: %v, Linq got %+v", err, l.linq.sent()[tried:])
	}
	l.say(t, linqMsg{chat: linqDM, from: linqAda, text: "back"})
	l.heard(t, 2)
	if err := l.reply(linqDM, "welcome back"); err != nil {
		t.Fatalf("a reply once they wrote again: %v", err)
	}

	// Nor does a send that never reached Linq, such as when the token can't be unsealed.
	seal := func(fn func(install map[string]any)) {
		t.Helper()
		var raw map[string]any
		if err := l.server.store.UpdateExtension(context.Background(), imessage.Name, "acme", &raw, func() error {
			fn(raw["install"].(map[string]any))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	var sealed any
	seal(func(in map[string]any) { sealed, in["token_sealed"] = in["token_sealed"], "not sealed" })
	tried = len(l.linq.sent())
	for range 5 {
		if err := l.reply(linqDM, "x"); err == nil || strings.Contains(err.Error(), "too many") {
			t.Fatalf("a send with no token: %v", err)
		}
	}
	seal(func(in map[string]any) { in["token_sealed"] = sealed })
	if err := l.reply(linqDM, "token back"); err != nil || len(l.linq.sent()) != tried+1 {
		t.Fatalf("a reply after sends that never reached Linq: %v, Linq got %+v", err, l.linq.sent()[tried:])
	}
}

// iMessage is one person to one agent. A group chat is heard by nobody and answered by nobody, even when
// everyone in it is allowed and opted in and the message is addressed to the line; there is no way to
// allow a group or an email, and groups, group conversations and email contacts an org kept from before
// reach nobody.
func TestIMessageGroupChatsAndEmailsReachNobody(t *testing.T) {
	l := newLinqOrg(t)
	ctx := context.Background()
	// Ada and Bo are allowed, and opt in by writing to the line directly.
	l.say(t, linqMsg{chat: linqDM, from: linqAda, text: "hi, Ada here"})
	l.say(t, linqMsg{chat: "8f392755-6865-4b18-880a-227f9d8b4502", from: linqBo, text: "hi, Bo here"})
	l.heard(t, 2)
	// In a group, nothing Ada says reaches the agent: untagged, @mentioning the line, or replying to it.
	if err := l.reply(linqDM, "Hello Ada."); err != nil {
		t.Fatal(err)
	}
	for _, m := range []linqMsg{
		{chat: linqGroup, from: linqAda, text: "lunch?", group: true},
		{chat: linqGroup, from: linqAda, text: "@line status?", group: true, mention: true},
		{chat: linqGroup, from: linqAda, text: "thanks!", group: true, replyTo: "sent-1"},
	} {
		if code := l.say(t, m); code != http.StatusOK {
			t.Fatalf("webhook status %d", code)
		}
	}
	l.heard(t, 2)
	if err := l.reply(linqGroup, "All green."); err == nil {
		t.Fatal("answered a group")
	}
	// No group can be allowed: the CLI's route is gone, and an email is not a phone number.
	if err := l.c.Post(ctx, "imessage/groups", map[string]string{"op": "allow", "chat": linqGroup, "agent": "cc-00000001"}, nil); err == nil {
		t.Fatal("bound a group")
	}
	if err := l.c.Post(ctx, "imessage/contacts", imessage.BindRequest{Op: "allow", Handle: "cara@example.com", Name: "Cara", Agent: "cc-00000001"}, nil); err == nil {
		t.Fatal("allowed an email")
	}
	l.say(t, linqMsg{chat: "8f392755-6865-4b18-880a-227f9d8b4503", from: "cara@example.com", text: "hi"})
	l.heard(t, 2)

	// An org that kept a bound group, a group conversation, and an opted-in email contact with a
	// conversation from before: none of them reach the agent or are answered.
	const old = "8f392755-6865-4b18-880a-227f9d8b4504"
	var raw map[string]any
	if err := l.server.store.UpdateExtension(ctx, imessage.Name, "acme", &raw, func() error {
		now := time.Unix(l.now.Load(), 0).UTC()
		raw["groups"] = []any{map[string]any{"chat": linqGroup, "agent": "laptop/cc-00000001", "by": "laptop", "at": now}}
		raw["pending"] = []any{map[string]any{"chat": linqGroup, "at": now}}
		raw["contacts"] = append(raw["contacts"].([]any), map[string]any{"ref": "cold", "handle": "cara@example.com", "name": "Cara",
			"agent": "laptop/cc-00000001", "opted_in": true, "by": "laptop", "at": now})
		raw["convs"] = append(raw["convs"].([]any),
			map[string]any{"chat": linqGroup, "agent": "laptop/cc-00000001", "group": true, "last_in": now},
			map[string]any{"chat": old, "agent": "laptop/cc-00000001", "handle": "cara@example.com", "last_in": now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.reply(linqGroup, "x"); err == nil {
		t.Fatal("answered a group kept from before")
	}
	if err := l.reply(old, "x"); err == nil {
		t.Fatal("answered an email kept from before")
	}
	l.say(t, linqMsg{chat: linqGroup, from: linqAda, text: "@line status?", group: true, mention: true})
	l.say(t, linqMsg{chat: old, from: "cara@example.com", text: "hi again"})
	l.heard(t, 2)
	// Ada, one to one, is heard and answered as before.
	if err := l.reply(linqDM, "Still here."); err != nil {
		t.Fatal(err)
	}
	if s := l.linq.sent(); len(s) != 2 || s[0].Chat != linqDM || s[1].Chat != linqDM {
		t.Fatalf("Linq got %+v", s)
	}
	var st imessage.Status
	if err := l.c.Post(ctx, "imessage/status", struct{}{}, &st); err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(st); strings.Contains(string(b), linqGroup) {
		t.Fatalf("status lists a group: %s", b)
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
	// With no line, nobody is allowed, and the command says so.
	err := l.c.Post(context.Background(), "imessage/contacts", imessage.BindRequest{Op: "allow", Handle: linqAda, Name: "Ada", Agent: "cc-00000001"}, nil)
	if err == nil || !strings.Contains(err.Error(), imessage.ErrNotConnected.Error()) {
		t.Fatalf("allowing someone with no line: %v, want %v", err, imessage.ErrNotConnected)
	}
}

func TestIMessageAPersistentAgentAnswersWithItsTool(t *testing.T) {
	l := newLinqOrg(t, newAgents(t, ""))
	var st persistent.Status
	if err := l.c.Post(context.Background(), "agents/create", persistent.Settings{Name: "ops", Key: "sk-ant-right"}, &st); err != nil {
		t.Fatal(err)
	}
	const cara = "+14155550103"
	if err := l.c.Post(context.Background(), "imessage/contacts", imessage.BindRequest{Op: "allow", Handle: "+1 415 555 0103", Name: "Cara", Persistent: "ops"}, nil); err != nil {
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

	// Removed and made again under its name, ops is another agent. Nobody is allowed for a removed one, and
	// Cara, allowed for the old one, reaches nobody, even were her contact kept; the name allows for the new one.
	ctx := context.Background()
	if err := l.c.Post(ctx, "agents/remove", map[string]string{"name": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	dee := imessage.BindRequest{Op: "allow", Handle: "+14155550104", Name: "Dee", Persistent: "ops"}
	if err := l.c.Post(ctx, "imessage/contacts", dee, nil); err == nil {
		t.Fatal("allowed someone for a removed persistent agent")
	}
	var fresh persistent.Status
	if err := l.c.Post(ctx, "agents/create", persistent.Settings{Name: "ops", Key: "sk-ant-right"}, &fresh); err != nil || fresh.Agent == st.Agent {
		t.Fatalf("making ops again: %v, it is %s, was %s", err, fresh.Agent, st.Agent)
	}
	var raw map[string]any
	if err := l.server.store.UpdateExtension(ctx, imessage.Name, "acme", &raw, func() error {
		kept, _ := raw["contacts"].([]any)
		raw["contacts"] = append(kept, map[string]any{"ref": "kept", "handle": cara, "name": "Cara", "agent": st.Agent,
			"opted_in": true, "by": "laptop", "at": time.Unix(l.now.Load(), 0).UTC()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new ops among the org's agents", func() bool {
		return slices.ContainsFunc(l.server.agents("acme"), func(a pool.Agent) bool { return a.ID == fresh.Agent && a.Status != pool.StatusOffline })
	})
	l.say(t, linqMsg{chat: linqDM, from: cara, text: "still there?"})
	if holdsText(t, l.c, fresh.Agent, "still there?") || len(l.linq.sent()) != 1 {
		t.Fatalf("the new ops heard the old one's contact; Linq got %+v", l.linq.sent())
	}
	if err := l.c.Post(ctx, "imessage/contacts", dee, nil); err != nil {
		t.Fatal(err)
	}
	var now imessage.Status
	if err := l.c.Post(ctx, "imessage/status", struct{}{}, &now); err != nil ||
		!slices.ContainsFunc(now.Contacts, func(k imessage.Contact) bool { return k.Name == "Dee" && k.Agent == fresh.Agent }) {
		t.Fatalf("Dee, allowed for ops: %+v %v, want her for %s", now.Contacts, err, fresh.Agent)
	}
}

// An agent's Messaging tab lists who reaches it on iMessage, to whoever may change the agent: each by a
// name and no more of their number than its end, under the org's line in full. An owner allows a person
// there by phone number, never one that reaches another agent; whoever may change the agent takes one back.
// An agent that is removed takes its contacts with it.
func TestIMessageContactsAreAllowedAndRevokedOnAnAgentsMessagingTab(t *testing.T) {
	linq := &fakeLinq{}
	api := httptest.NewServer(linq)
	t.Cleanup(api.Close)
	l := newLab(t, &imessage.Ext{API: api.URL}, newAgents(t, ""))
	ctx := context.Background()
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, pool.AcceptOrg)
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, pool.AcceptOrg)
	for _, name := range []string{"ops", "triage"} {
		if code := l.ada.call("POST", "agents?org=lab", true, map[string]any{"name": name, "key": "sk-ant-right"}, nil); code != http.StatusCreated {
			t.Fatalf("making %s: %d", name, code)
		}
	}
	if err := desk.Post(ctx, "agents/create", persistent.Settings{Name: "bob", Personal: true, Key: "sk-ant-right"}, nil); err != nil {
		t.Fatal(err)
	}
	imessageOf := func(b *browser, name string) extensions.AgentSource {
		t.Helper()
		a := consoleAgents(t, b)[name]
		i := slices.IndexFunc(a.Sources, func(s extensions.AgentSource) bool { return s.Kind == imessage.Name })
		if i < 0 {
			t.Fatalf("%s's sources: %+v, want iMessage", name, a.Sources)
		}
		return a.Sources[i]
	}
	allow := func(b *browser, agent string, c extensions.NewContact) int {
		return b.call("POST", "agents/"+agent+"/contacts/imessage?org=lab", true, c, nil)
	}
	ada := extensions.NewContact{Address: "+1 (415) 555-0101", Name: "Ada"}
	if s := imessageOf(l.ada, "ops"); !s.Allows || s.Connected || len(s.Contacts) != 0 {
		t.Fatalf("before the org has a line: %+v", s)
	}
	if code := allow(l.ada, "ops", ada); code != http.StatusBadRequest {
		t.Fatalf("allowing someone with no line: %d, want it refused", code)
	}
	ask, done := asking(t, laptop.Client, func(c pool.Client) error {
		return c.Post(ctx, "imessage/connect", imessage.ConnectRequest{Token: "linq-token", Line: linqLine}, nil)
	})
	if code := decide(l.ada, ask, true); code != http.StatusNoContent {
		t.Fatalf("Ada approving the line: %d", code)
	}
	if err := finished(t, "connecting the line", done); err != nil {
		t.Fatal(err)
	}

	// Only an owner allows anyone, even to a member's own agent.
	if code := allow(l.bob, "ops", ada); code != http.StatusForbidden {
		t.Fatalf("a member allowing someone for the org's agent: %d, want it refused", code)
	}
	if code := allow(l.bob, "bob", ada); code != http.StatusForbidden {
		t.Fatalf("a member allowing someone for his own agent: %d, want it refused", code)
	}
	for _, bad := range []extensions.NewContact{{Address: "555", Name: "Ada"}, {Address: linqAda}, {Address: linqGroup, Name: "On Call"}, {Address: "ada@example.com", Name: "Ada"}} {
		if code := allow(l.ada, "ops", bad); code != http.StatusBadRequest {
			t.Fatalf("allowing %+v: %d, want it refused", bad, code)
		}
	}
	if code := allow(l.ada, "ops", ada); code != http.StatusOK {
		t.Fatalf("allowing Ada for ops: %d", code)
	}
	if code := allow(l.ada, "triage", extensions.NewContact{Address: linqAda, Name: "Ada"}); code != http.StatusBadRequest {
		t.Fatalf("allowing ops's contact for triage: %d, want it refused", code)
	}
	if code := allow(l.ada, "triage", extensions.NewContact{Address: linqBo, Name: "Bo"}); code != http.StatusOK {
		t.Fatalf("allowing Bo for triage: %d", code)
	}

	s := imessageOf(l.ada, "ops")
	if !s.Connected || s.AnswersAs != linqLine || len(s.Contacts) != 1 ||
		s.Contacts[0].Name != "Ada" || s.Contacts[0].Shown != "…0101" || s.Contacts[0].Ref == "" {
		t.Fatalf("ops on iMessage: %+v", s)
	}
	var page json.RawMessage
	if code := l.ada.call("GET", "agents?org=lab", true, nil, &page); code != http.StatusOK || strings.Contains(string(page), "5550101") || strings.Contains(string(page), "5550102") {
		t.Fatalf("the page gives a contact's number away: %d %s", code, page)
	}
	// Bob, who can't change ops, sees the line people text, and not who texts it.
	if s := imessageOf(l.bob, "ops"); len(s.Contacts) != 0 || s.AnswersAs != linqLine {
		t.Fatalf("Bob sees ops on iMessage as %+v", s)
	}

	// A contact is taken back by its ref, on its own agent's tab only.
	revoke := func(b *browser, agent, ref string) int {
		return b.call("DELETE", "agents/"+agent+"/contacts/imessage/"+url.PathEscape(ref)+"?org=lab", true, nil, nil)
	}
	ref := s.Contacts[0].Ref
	if code := revoke(l.bob, "ops", ref); code != http.StatusForbidden {
		t.Fatalf("a member taking back ops's contact: %d, want it refused", code)
	}
	if code := revoke(l.ada, "triage", ref); code != http.StatusNotFound {
		t.Fatalf("taking back ops's contact from triage: %d, want it refused", code)
	}
	if code := revoke(l.ada, "ops", ref); code != http.StatusOK {
		t.Fatalf("taking back Ada from ops: %d", code)
	}
	if s := imessageOf(l.ada, "ops"); len(s.Contacts) != 0 {
		t.Fatalf("after taking Ada back, ops has %+v", s.Contacts)
	}
	if code := allow(l.ada, "triage", extensions.NewContact{Address: linqAda, Name: "Ada"}); code != http.StatusOK {
		t.Fatalf("allowing Ada for triage once ops let her go: %d", code)
	}

	// Removing triage takes back everyone it had, so an agent made by its name again starts with nobody.
	if code := l.ada.call("DELETE", "agents/triage?org=lab", true, nil, nil); code != http.StatusOK {
		t.Fatalf("removing triage: %d", code)
	}
	var st imessage.Status
	if err := laptop.Post(ctx, "imessage/status", struct{}{}, &st); err != nil || len(st.Contacts) != 0 {
		t.Fatalf("after triage is removed: %+v %v", st, err)
	}
}
