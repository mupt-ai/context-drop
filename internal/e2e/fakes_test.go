package e2e

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/api/orgserver/orgtest/workertransport"
	"contextdrop.dev/context-drop/internal/pool"
)

// ── Fake Linear HTTP API (OAuth + GraphQL) ──────────────────────────────────

type fakeLinearAPI struct {
	*httptest.Server

	mu            sync.Mutex
	oauthGrants   []string
	oauthCodes    []string
	comments      []fakeLinearComment
	graphqlCalls  []string
	webhookSecret string
}

type fakeLinearComment struct {
	ID      string
	IssueID string
	Body    string
	User    string
	At      time.Time
}

func newFakeLinearAPI() *fakeLinearAPI {
	f := &fakeLinearAPI{}
	f.Server = httptest.NewServer(f)
	return f
}

func (f *fakeLinearAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/oauth/token" {
		_ = r.ParseForm()
		f.mu.Lock()
		f.oauthGrants = append(f.oauthGrants, r.PostForm.Get("grant_type"))
		f.oauthCodes = append(f.oauthCodes, r.PostForm.Get("code"))
		n := len(f.oauthGrants)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fmt.Sprintf("lin_oauth_access_%d", n),
			"refresh_token": fmt.Sprintf("lin_oauth_refresh_%d", n),
			"expires_in":    86400,
		})
		return
	}

	var in struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)

	f.mu.Lock()
	f.graphqlCalls = append(f.graphqlCalls, strings.TrimSpace(in.Query))
	f.mu.Unlock()

	issueObj := func(identifier string) map[string]any {
		return map[string]any{
			"id":            "issue-uuid-1",
			"identifier":    identifier,
			"title":         "Deploy staging cluster",
			"url":           "https://linear.app/acme/issue/" + identifier,
			"state":         map[string]any{"name": "In Progress"},
			"team":          map[string]any{"id": "team-eng", "key": "ENG"},
			"priorityLabel": "High",
		}
	}

	var data any
	switch q := in.Query; {
	case strings.Contains(q, "viewer") && strings.Contains(q, "organization"):
		data = map[string]any{
			"viewer":       map[string]any{"id": "lin-app-user", "name": "Context Drop App"},
			"organization": map[string]any{"id": "lin-org-acme", "name": "Acme Linear"},
		}
	case strings.Contains(q, "webhookCreate"):
		input, _ := in.Variables["input"].(map[string]any)
		f.mu.Lock()
		f.webhookSecret, _ = input["secret"].(string)
		f.mu.Unlock()
		data = map[string]any{"webhookCreate": map[string]any{"success": true, "webhook": map[string]any{"id": "lin-hook-1"}}}
	case strings.Contains(q, "webhookDelete"):
		data = map[string]any{"webhookDelete": map[string]any{"success": true}}
	case strings.Contains(q, "commentCreate"):
		input, _ := in.Variables["input"].(map[string]any)
		body, _ := input["body"].(string)
		issueID, _ := input["issueId"].(string)
		f.mu.Lock()
		id := fmt.Sprintf("lin-c-%d", len(f.comments)+1)
		cm := fakeLinearComment{ID: id, IssueID: issueID, Body: body, User: "Context Drop App", At: time.Now().UTC()}
		f.comments = append(f.comments, cm)
		f.mu.Unlock()
		data = map[string]any{
			"commentCreate": map[string]any{
				"success": true,
				"comment": map[string]any{"id": id, "url": "https://linear.app/acme/issue/ENG-42#" + id, "createdAt": cm.At},
			},
		}
	case strings.Contains(q, "comments("):
		f.mu.Lock()
		nodes := make([]map[string]any, 0, len(f.comments))
		for _, cm := range f.comments {
			nodes = append(nodes, map[string]any{
				"id":        cm.ID,
				"body":      cm.Body,
				"url":       "https://linear.app/acme/issue/ENG-42#" + cm.ID,
				"createdAt": cm.At,
				"user":      map[string]any{"name": cm.User, "displayName": cm.User},
			})
		}
		f.mu.Unlock()
		data = map[string]any{"issue": map[string]any{"comments": map[string]any{"nodes": nodes}}}
	case strings.Contains(q, "issues("):
		data = map[string]any{"issues": map[string]any{"nodes": []any{issueObj("ENG-42")}}}
	case strings.Contains(q, "teams"):
		data = map[string]any{"teams": map[string]any{"nodes": []any{map[string]any{"id": "team-eng", "key": "ENG", "name": "Engineering"}}}}
	case strings.Contains(q, "issue("):
		data = map[string]any{"issue": issueObj("ENG-42")}
	default:
		data = map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (f *fakeLinearAPI) commentBodies() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.comments))
	for i, c := range f.comments {
		out[i] = c.Body
	}
	return out
}

func (f *fakeLinearAPI) signCommentEvent(secret, commentID, actorName, body string) ([]byte, http.Header) {
	raw, _ := json.Marshal(map[string]any{
		"action":           "create",
		"type":             "Comment",
		"organizationId":   "lin-org-acme",
		"webhookTimestamp": time.Now().UnixMilli(),
		"actor":            map[string]any{"name": actorName},
		"data": map[string]any{
			"id":      commentID,
			"body":    body,
			"issueId": "issue-uuid-1",
		},
	})
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	hdr.Set("Linear-Signature", hex.EncodeToString(mac.Sum(nil)))
	return raw, hdr
}

// ── Fake Slack HTTP API (OAuth, chat.postMessage, conversations.*, users.*) ─

type slackPostedMessage struct {
	Channel  string
	ThreadTS string
	TS       string
	Text     string
	Username string
	Auth     string
}

type slackAPICall struct {
	Method string
	Args   map[string]any
	Auth   string
}

type fakeSlackAPI struct {
	*httptest.Server

	mu       sync.Mutex
	seq      int
	calls    []slackAPICall
	posted   []slackPostedMessage
	channels map[string][]map[string]any // channel -> messages
	threads  map[string][]map[string]any // channel/thread_ts -> replies
	oauthMap map[string]fakeSlackOAuth   // code -> install response
}

type fakeSlackOAuth struct {
	Token     string
	TeamID    string
	TeamName  string
	BotUserID string
	UserID    string
	UserName  string
}

func newFakeSlackAPI() *fakeSlackAPI {
	f := &fakeSlackAPI{
		channels: map[string][]map[string]any{
			"C0123DEPLOYS": {},
			"C0123GENERAL": {},
			"D0123ALX":     {},
		},
		threads:  map[string][]map[string]any{},
		oauthMap: map[string]fakeSlackOAuth{},
	}
	f.Server = httptest.NewServer(f)
	return f
}

func (f *fakeSlackAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	method := strings.TrimPrefix(r.URL.Path, "/")
	args := map[string]any{}
	if r.Method == http.MethodPost && strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		_ = r.ParseForm()
		for k, v := range r.PostForm {
			if len(v) > 0 {
				args[k] = v[0]
			}
		}
	} else if r.Method == http.MethodPost {
		_ = json.NewDecoder(r.Body).Decode(&args)
	}
	for k, v := range r.URL.Query() {
		if len(v) > 0 {
			args[k] = v[0]
		}
	}

	auth := r.Header.Get("Authorization")
	f.mu.Lock()
	f.calls = append(f.calls, slackAPICall{Method: method, Args: args, Auth: auth})
	f.seq++
	ts := fmt.Sprintf("1700000%03d.000100", f.seq)
	f.mu.Unlock()

	str := func(k string) string {
		v, _ := args[k].(string)
		return v
	}

	switch method {
	case "oauth.v2.access":
		code := str("code")
		f.mu.Lock()
		inst, ok := f.oauthMap[code]
		f.mu.Unlock()
		if !ok {
			inst = fakeSlackOAuth{
				Token:     "xoxb-oauth-" + code,
				TeamID:    "T_ACME",
				TeamName:  "Acme",
				BotUserID: "U0BOT_ACME",
				UserID:    "U0000ALX",
				UserName:  "Alex",
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":           true,
			"access_token": inst.Token,
			"scope":        "channels:read,channels:history,chat:write,chat:write.customize,im:read,im:write,im:history,users:read,reactions:write",
			"bot_user_id":  inst.BotUserID,
			"authed_user":  map[string]any{"id": inst.UserID},
			"team":         map[string]any{"id": inst.TeamID, "name": inst.TeamName},
		})
	case "openid.connect.token":
		code := str("code")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "access_token": "oidc-" + code})
	case "openid.connect.userInfo":
		code := strings.TrimPrefix(strings.TrimPrefix(auth, "Bearer "), "oidc-")
		f.mu.Lock()
		inst, ok := f.oauthMap[code]
		f.mu.Unlock()
		if !ok {
			inst = fakeSlackOAuth{TeamID: "T_ACME", UserID: "U0000SAM", UserName: "Sam"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":                        true,
			"sub":                       inst.UserID,
			"name":                      inst.UserName,
			"https://slack.com/team_id": inst.TeamID,
		})
	case "chat.postMessage":
		ch := str("channel")
		text := str("text")
		threadTS := str("thread_ts")
		username := str("username")
		msg := map[string]any{
			"ts":        ts,
			"text":      text,
			"user":      "U0BOT",
			"bot_id":    "B0BOT",
			"username":  username,
			"thread_ts": threadTS,
		}
		f.mu.Lock()
		f.posted = append(f.posted, slackPostedMessage{
			Channel: ch, ThreadTS: threadTS, TS: ts, Text: text, Username: username, Auth: auth,
		})
		if threadTS != "" {
			key := ch + "/" + threadTS
			f.threads[key] = append(f.threads[key], msg)
		} else {
			f.channels[ch] = append(f.channels[ch], msg)
			f.threads[ch+"/"+ts] = []map[string]any{msg}
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": ch, "ts": ts})
	case "conversations.list":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"channels": []map[string]any{
				{"id": "C0123DEPLOYS", "name": "deploys", "is_channel": true, "is_member": true},
				{"id": "C0123GENERAL", "name": "general", "is_channel": true, "is_member": true},
			},
		})
	case "conversations.join":
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": map[string]any{"id": str("channel")}})
	case "conversations.open":
		userID := str("users")
		chID := "D0123ALX"
		if userID == "U0000SAM" {
			chID = "D0123SAM"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": map[string]any{"id": chID}})
	case "conversations.info":
		ch := str("channel")
		name := "deploys"
		if ch == "C0123GENERAL" {
			name = "general"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": map[string]any{"id": ch, "name": name, "is_member": true}})
	case "conversations.history":
		ch := str("channel")
		f.mu.Lock()
		msgs := slices.Clone(f.channels[ch])
		f.mu.Unlock()
		if msgs == nil {
			msgs = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": msgs})
	case "conversations.replies":
		key := str("channel") + "/" + str("ts")
		f.mu.Lock()
		msgs := slices.Clone(f.threads[key])
		f.mu.Unlock()
		if msgs == nil {
			msgs = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": msgs})
	case "users.list":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"members": []map[string]any{
				{"id": "U0000ALX", "name": "alex", "real_name": "Alex", "profile": map[string]any{"display_name": "Alex", "email": "alex@acme.test"}},
				{"id": "U0000SAM", "name": "sam", "real_name": "Sam", "profile": map[string]any{"display_name": "Sam", "email": "sam@acme.test"}},
			},
		})
	case "users.info":
		uid := str("user")
		name := "Alex"
		handle := "alex"
		if uid == "U0000SAM" {
			name, handle = "Sam", "sam"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":   true,
			"user": map[string]any{"id": uid, "name": handle, "real_name": name, "profile": map[string]any{"display_name": name}},
		})
	case "apps.manifest.create":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"app_id": "A0E2EORG",
			"credentials": map[string]any{
				"client_id":          "e2e-slack-org-cid",
				"client_secret":      "e2e-slack-org-csec",
				"signing_secret":     "e2e-slack-org-ssec",
				"verification_token": "v",
			},
		})
	case "tooling.tokens.rotate":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":            true,
			"token":         "xoxe.xoxp-e2e-rotated",
			"refresh_token": "xoxe-e2e-refresh-2",
			"team_id":       "T_ACME",
			"user_id":       "U0000ALX",
			"exp":           time.Now().Add(12 * time.Hour).Unix(),
		})
	case "reactions.add", "reactions.remove":
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	case "auth.test":
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "team_id": "T_ACME", "user_id": "U0BOT"})
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}
}

func (f *fakeSlackAPI) postedMessages() []slackPostedMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posted)
}

func (f *fakeSlackAPI) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Method == method {
			n++
		}
	}
	return n
}

func (f *fakeSlackAPI) signEvent(secret, eventID string, event map[string]any) ([]byte, http.Header) {
	raw, _ := json.Marshal(map[string]any{
		"type":     "event_callback",
		"team_id":  "T_ACME",
		"event_id": eventID,
		"event":    event,
	})
	ts := fmt.Sprintf("%d", time.Now().Unix())
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + ts + ":"))
	mac.Write(raw)
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	hdr.Set("X-Slack-Request-Timestamp", ts)
	hdr.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	return raw, hdr
}

// ── Fake Hires Worker ───────────────────────────────────────────

type workerTurnRecord struct {
	Org   string
	Agent string
	ID    string
	Text  string
	Tools []string // the tools the server offered the model
	Said  string
}

type fakeAgentsWorker struct {
	*httptest.Server
	secret string

	mu    sync.Mutex
	turns []workerTurnRecord
}

func newFakeAgentsWorker(secret string) *fakeAgentsWorker {
	f := &fakeAgentsWorker{secret: secret}
	f.Server = httptest.NewServer(f)
	return f
}

func (f *fakeAgentsWorker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/agent" {
		workertransport.WorkerSession(w, r, f.secret, f.runInput)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("X-Agents-Token") != f.secret {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
		return
	}

	switch r.URL.Path {
	case "/v1/check", "/v1/computer/check":
		_ = json.NewEncoder(w).Encode(map[string]string{"failed": ""})
	case "/v1/forget", "/v1/computer/kill":
		_ = json.NewEncoder(w).Encode(map[string]any{})
	case "/v1/read":
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": []any{}})

	default:
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
	}
}

type workerInput struct {
	Org, Agent, ID, Text, API, Token, Scope string
	Tools                                   []struct{ Name string }
}

func (f *fakeAgentsWorker) runInput(_ context.Context, in workerInput, _ <-chan workertransport.Offer) (int, any) {

	turn := workerTurnRecord{Org: in.Org, Agent: in.Agent, ID: in.ID, Text: in.Text}
	for _, t := range in.Tools {
		turn.Tools = append(turn.Tools, t.Name)
	}
	turn.Said = "ack: " + in.Text
	// Commit user + assistant entries into the hire's server-side log.
	if in.API != "" && in.Token != "" {
		// "call TOOL {…}" is the model deciding to call a tool, even one it was not offered.
		if call, ok := strings.CutPrefix(in.Text[strings.LastIndex(in.Text, "\n")+1:], "call "); ok {
			name, args, _ := strings.Cut(call, " ")
			turn.Said = "tool " + name + ": " + f.callTool(in.API, in.Org, in.Token, in.ID, in.Scope, name, json.RawMessage(args))
		}
		f.commitLogTurn(in.API, in.Org, in.Token, in.ID, in.Scope, in.Text, turn.Said)
	}
	f.mu.Lock()
	f.turns = append(f.turns, turn)
	f.mu.Unlock()
	return http.StatusOK, map[string]string{"failed": ""}
}

// callTool calls one of the hire's tools on the server, as the worker does for the model.
func (f *fakeAgentsWorker) callTool(apiURL, org, token, turn, scope, name string, args json.RawMessage) string {
	raw, _ := json.Marshal(map[string]any{"tool": name, "args": args, "turn": turn, "scope": scope})
	req, _ := http.NewRequest(http.MethodPost, apiURL+"/v1/"+org+"/agents/tool", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "failed: " + err.Error()
	}
	defer resp.Body.Close()
	var out struct {
		Text  string
		Error struct{ Message string }
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusOK {
		return "refused: " + out.Error.Message
	}
	return out.Text
}

func (f *fakeAgentsWorker) commitLogTurn(apiURL, org, token, jobID, scope, text, said string) {
	post := func(path string, body any, out any) error {
		raw, _ := json.Marshal(body)
		req, err := http.NewRequest(http.MethodPost, apiURL+"/v1/"+org+"/agents/"+path, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s: %s", resp.Status, data)
		}
		if out != nil {
			return json.Unmarshal(data, out)
		}
		return nil
	}
	var opened struct {
		Entries []struct {
			Seq int64 `json:"seq"`
		} `json:"entries"`
	}
	if err := post("log/open", map[string]any{"seq": 0, "id": "", "scope": scope, "turn": jobID}, &opened); err != nil {
		return
	}
	var last int64
	for _, e := range opened.Entries {
		if e.Seq > last {
			last = e.Seq
		}
	}
	userEntry, _ := json.Marshal(map[string]any{"role": "user", "job": jobID, "text": text})
	if err := post("log/commit", map[string]any{"scope": scope, "turn": jobID, "seq": last + 1, "id": fmt.Sprintf("u-%d", last+1), "data": string(userEntry)}, nil); err != nil {
		return
	}
	asstEntry, _ := json.Marshal(map[string]any{"role": "assistant", "text": said})
	_ = post("log/commit", map[string]any{"scope": scope, "turn": jobID, "seq": last + 2, "id": fmt.Sprintf("a-%d", last+2), "data": string(asstEntry)}, nil)
}

func (f *fakeAgentsWorker) snapshotTurns() []workerTurnRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.turns)
}

// ── Fake Local Machine (pool.Local backed by real pool.Daemon WebSocket) ────

type deliveredMessage struct {
	Session string
	Text    string
	From    string
	At      time.Time
}

type fakeLocalMachine struct {
	name   string
	mu     sync.Mutex
	agents []pool.Agent
	sent   []deliveredMessage
}

var _ pool.Local = (*fakeLocalMachine)(nil)

func newFakeLocalMachine(name string, sessionIDs ...string) *fakeLocalMachine {
	ags := make([]pool.Agent, 0, len(sessionIDs))
	for _, sid := range sessionIDs {
		ags = append(ags, pool.Agent{
			ID:         name + "/" + sid,
			Machine:    name,
			Kind:       "claude",
			Role:       "main",
			Name:       "Agent " + sid,
			Cwd:        "/work/repo",
			Status:     "working",
			LastActive: time.Now().UTC().Format(time.RFC3339),
		})
	}
	return &fakeLocalMachine{name: name, agents: ags}
}

func (m *fakeLocalMachine) Agents(_ context.Context) ([]pool.Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.agents), nil
}

func (m *fakeLocalMachine) Read(_ context.Context, in pool.LocalRead) (pool.ReadResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.agents {
		if a.ID == m.name+"/"+in.ID || a.ID == in.ID {
			return pool.ReadResult{Agent: a, Entries: []pool.Entry{}}, nil
		}
	}
	return pool.ReadResult{}, pool.Errorf("not_found", "no session %s", in.ID)
}

func (m *fakeLocalMachine) Send(_ context.Context, in pool.LocalSend) (pool.SendResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, deliveredMessage{
		Session: in.ID,
		Text:    in.Text,
		From:    in.From,
		At:      time.Now(),
	})
	return pool.SendResult{ID: m.name + "/" + in.ID, Delivered: true}, nil
}

func (m *fakeLocalMachine) Ask(_ context.Context, in pool.LocalAsk) (pool.AskResult, error) {
	return pool.AskResult{ID: in.ID, Answer: "answer to: " + in.Question}, nil
}

func (m *fakeLocalMachine) Seen(_ context.Context, _ pool.LocalSeen) (pool.SeenResult, error) {
	return pool.SeenResult{}, nil
}

func (m *fakeLocalMachine) deliveries() []deliveredMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.sent)
}
