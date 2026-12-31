package extensions_test

import (
	"context"
	"contextdrop.dev/context-drop/e2e/internal/harness"
	"contextdrop.dev/context-drop/mods/messages"
	mail "contextdrop.dev/context-drop/mods/messages/api"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/extensions"
	"contextdrop.dev/context-drop/extensions/api"
	"contextdrop.dev/context-drop/extensions/github"
	gh "contextdrop.dev/context-drop/extensions/github/api"
	"contextdrop.dev/context-drop/extensions/linear"
	lin "contextdrop.dev/context-drop/extensions/linear/api"
	"contextdrop.dev/context-drop/extensions/slack"
	sl "contextdrop.dev/context-drop/extensions/slack/api"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/storage"
)

type mock struct {
	t         *testing.T
	name      string
	admin     bool
	refresh   int
	otherTeam bool
}

func (m *mock) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "mock.invalid" {
		m.t.Fatalf("unexpected host %s", r.URL.Host)
	}
	reply := func(s string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(s)), Header: http.Header{}}, nil
	}
	if r.URL.Path == "/token" {
		if r.Method != "POST" || r.FormValue("client_secret") != "fixture-secret" || r.FormValue("client_id") != "client" {
			m.t.Error("missing client credentials")
		}
		if r.FormValue("grant_type") == "refresh_token" {
			m.refresh++
			if r.FormValue("refresh_token") != "fixture-refresh" {
				m.t.Error("missing refresh")
			}
			return reply(`{"access_token":"fresh","expires_in":7200}`)
		}
		if r.FormValue("code") != "example" || r.FormValue("redirect_uri") != "https://mock.invalid/"+m.name+"/oauth" {
			m.t.Error("bad code exchange")
		}
		switch m.name {
		case "linear":
			return reply(`{"access_token":"fixture-token","refresh_token":"fixture-refresh","expires_in":1}`)
		case "slack":
			if m.otherTeam {
				return reply(`{"ok":true,"access_token":"fixture-token","team":{"id":"43"},"bot_user_id":"B"}`)
			}
			return reply(`{"ok":true,"access_token":"fixture-token","team":{"id":"42"},"bot_user_id":"B"}`)
		default:
			return reply(`{"access_token":"fixture-token"}`)
		}
	}
	body := ""
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
	}
	check := func(token string, contains ...string) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			m.t.Errorf("incorrect bearer on %s", r.URL.Path)
		}
		for _, s := range contains {
			if !strings.Contains(body, s) {
				m.t.Errorf("missing %s on %s", s, r.URL.Path)
			}
		}
	}
	switch r.URL.Path {
	case "/api/app/installations/42":
		check("app")
		return reply(`{"account":{"type":"Organization","login":"org"}}`)
	case "/api/user/installations/42/repositories":
		check("fixture-token")
		return reply(`{"repositories":[]}`)
	case "/api/user/memberships/orgs/org":
		check("fixture-token")
		if !m.admin {
			return reply(`{"role":"member","state":"active"}`)
		}
		return reply(`{"role":"admin","state":"active"}`)
	case "/api/app/installations/42/access_tokens":
		check("app", `"repositories":["repo"]`, `"issues":`)
		return reply(`{"token":"installation"}`)
	case "/api/repos/org/repo/issues/7":
		check("installation")
		return reply(`{"id":7,"title":"sample"}`)
	case "/api/repos/org/repo/issues/7/comments":
		check("installation", `"body":"hello"`)
		return reply(`{"id":123}`)
	case "/api/conversations.info":
		check("fixture-token")
		if r.URL.Query().Get("channel") != "C" {
			m.t.Error("wrong channel")
		}
		return reply(`{"ok":true,"channel":{"id":"C","name":"sample"}}`)
	case "/api/chat.postMessage":
		check("fixture-token", `"channel":"C"`, `"thread_ts":"1"`, `"text":"hello"`)
		return reply(`{"ok":true,"ts":"123"}`)
	case "/api":
		switch {
		case strings.Contains(body, "viewer"):
			check("fixture-token")
			return reply(`{"data":{"viewer":{"id":"B"},"organization":{"id":"42"}}}`)
		case strings.Contains(body, "commentCreate"):
			check("fresh", `"issueId":"issue"`, `"body":"hello"`, `"parentId":"E"`)
			return reply(`{"data":{"commentCreate":{"success":true,"comment":{"id":"123"}}}}`)
		case strings.Contains(body, "issue("):
			check("fresh", `"id":"issue"`)
			return reply(`{"data":{"issue":{"id":"issue","title":"sample"}}}`)
		}
	}
	m.t.Errorf("unexpected route %s", r.URL.Path)
	return nil, errors.New("unexpected request")
}

type relay struct {
	t    *testing.T
	host *modkit.Host
}

func (s relay) Invoke(name string, in json.RawMessage) (json.RawMessage, error) {
	r := httptest.NewRequest("POST", "/invoke", strings.NewReader(fmt.Sprintf(`{"name":%q,"input":%s}`, name, in)))
	r.Header.Set("Authorization", "Bearer test")
	w := httptest.NewRecorder()
	s.host.ServeHTTP(w, r)
	var out core.Response
	if strings.Contains(w.Body.String(), "fixture-") {
		s.t.Fatal("credential in relay response")
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		return nil, out.Error
	}
	return out.Result, nil
}

func signed(name string, now time.Time, account string) *http.Request {
	h := http.Header{}
	body, header, prefix, base := "", "", "", ""
	switch name {
	case "github":
		h.Set("X-GitHub-Event", "issue_comment")
		header, prefix = "X-Hub-Signature-256", "sha256="
		body = fmt.Sprintf(`{"installation":{"id":%s},"action":"created","repository":{"full_name":"org/repo"},"issue":{"number":7},"comment":{"body":"hello"},"sender":{"login":"user"}}`, account)
	case "slack":
		ts := fmt.Sprint(now.Unix())
		h.Set("X-Slack-Request-Timestamp", ts)
		header, prefix, base = "X-Slack-Signature", "v0=", "v0:"+ts+":"
		body = fmt.Sprintf(`{"team_id":%q,"event_id":"E","type":"event_callback","event":{"type":"message","text":"hello","user":"user","channel":"C","ts":"1"}}`, account)
	case "linear":
		header = "Linear-Signature"
		body = fmt.Sprintf(`{"organizationId":%q,"webhookTimestamp":%d,"type":"Comment","action":"create","data":{"id":"E","issueId":"issue","body":"hello","userId":"user"}}`, account, now.UnixMilli())
	}
	if name == "slack" && account == "missing-ts" {
		body = `{"team_id":"42","event_id":"missing","type":"event_callback","event":{"type":"message","text":"hello","user":"user","channel":"C"}}`
	}
	mac := hmac.New(sha256.New, []byte("fixture-hook"))
	io.WriteString(mac, base+body)
	h.Set(header, prefix+hex.EncodeToString(mac.Sum(nil)))
	r := httptest.NewRequest("POST", "/"+name+"/webhook", strings.NewReader(body))
	r.Header = h
	return r
}

func TestProviders(t *testing.T) {
	db := os.Getenv("CONTEXT_DROP_TEST_POSTGRES")
	if db == "" {
		t.Skip("requires isolated Postgres")
	}
	dir := harness.Build(t, "../../examples/dispatch", "../../cmd/cdrop")
	for _, client := range []api.Client{gh.Client(), sl.Client(), lin.Client()} {
		t.Run(client.Name, func(t *testing.T) {
			name := client.Name
			org := fmt.Sprintf("test-%d", time.Now().UnixNano())
			upstream := &mock{t: t, name: name}
			attempts := 0
			interrupted, cancel := context.WithCancel(t.Context())
			defer cancel()
			var got extensions.Incoming
			cfg := extensions.Config{APIURL: "https://mock.invalid/api", AuthorizeURL: "https://mock.invalid/start", TokenURL: "https://mock.invalid/token", RedirectURL: "https://mock.invalid/" + name + "/oauth", ClientID: "client", ClientSecret: "fixture-secret", WebhookSecret: "fixture-hook", Key: []byte(strings.Repeat("x", 32)), Transport: upstream,
				Deliver: func(ctx modkit.Context, in extensions.Incoming) error {
					if ctx.Caller().ID != name || ctx.Self().Namespace != org {
						t.Error("wrong service context")
					}
					attempts++
					if attempts == 1 {
						cancel()
						return errors.New("retry")
					}
					got = in
					return nil
				}}
			target := map[string]string{"github": "org/repo#7", "slack": "C", "linear": "issue"}[name]
			start := func(ns string) relay {
				var d modkit.Definition
				schema := storage.Schema{Mod: name}
				switch name {
				case "github":
					d = github.Mod(cfg, func(context.Context) (string, error) { return "app", nil })
					schema.Migrations = github.Migrations()
					schema.Statements = github.Statements()
				case "linear":
					d = linear.Mod(cfg)
					schema.Migrations = linear.Migrations()
					schema.Statements = linear.Statements()
				case "slack":
					d = slack.Mod(cfg)
					schema.Migrations = slack.Migrations()
					schema.Statements = slack.Statements()
				}
				runtime := core.New(core.Config{Authenticate: func(context.Context, string) (core.Identity, error) {
					return core.Identity{ID: "person:one", Namespace: ns}, nil
				}, Authorize: func(context.Context, core.Identity, core.Access) bool { return true }})
				host := modkit.NewHost(runtime, ns)
				t.Cleanup(func() { host.Close(); runtime.Close() })
				if err := host.Install(storage.Postgres(db, ns, schema, storage.Schema{Mod: "messages", Migrations: messages.Migrations(), Statements: messages.Statements()}), d, messages.Mod()); err != nil {
					t.Fatal(err)
				}
				return relay{t, host}
			}
			s := start(org)
			request := func(r *http.Request, status int) {
				t.Helper()
				w := httptest.NewRecorder()
				s.host.ServeHTTP(w, r)
				if w.Code != status || strings.Contains(w.Body.String(), "fixture-") {
					t.Fatalf("%s got %d want %d", r.URL.Path, w.Code, status)
				}
			}
			connect := func() string {
				a, err := client.Connect(s)
				if err != nil {
					t.Fatal(err)
				}
				u, err := url.Parse(a.URL)
				if err != nil || u.Query().Get("state") == "" || u.Path != "/start" {
					t.Fatal("invalid auth URL")
				}
				return "/" + name + "/oauth?code=example&installation_id=42&state=" + url.QueryEscape(u.Query().Get("state"))
			}
			callback := func(path string, code int) { request(httptest.NewRequest("GET", path, nil), code) }
			if name == "github" {
				callback(connect(), 403)
				upstream.admin = true
			}
			path := connect()
			callback(path+"bad", 403)
			callback(path, 204)
			callback(path, 403)
			if err := s.host.Close(); err != nil {
				t.Fatal(err)
			}
			s = start(org)
			st, err := client.Status(s)
			if err != nil || !st.Connected || st.By != "person:one" || st.Account != "42" {
				t.Fatal(st, err)
			}
			if other, err := client.Status(start(org + "-other")); err != nil || other.Connected {
				t.Fatal("org isolation", err)
			}
			item, err := client.Read(s, target)
			if err != nil || item.Text != "sample" {
				t.Fatal(item, err)
			}
			receipt, err := client.Send(s, api.Message{Target: target, Text: "hello", Thread: map[string]string{"slack": "1", "linear": "E"}[name]})
			if err != nil || receipt.ID != "123" {
				t.Fatal(receipt, err)
			}
			if name == "linear" && upstream.refresh != 1 {
				t.Fatal("refresh not persisted")
			}
			now := time.Now()
			bad := signed(name, now, "42")
			bad.Header = http.Header{}
			request(bad, 403)
			request(signed(name, now, "43"), 403)
			if name != "github" {
				request(signed(name, now.Add(-time.Hour), "42"), 403)
			}
			request(signed(name, now, "42").WithContext(interrupted), 503)
			if err := s.host.Close(); err != nil {
				t.Fatal(err)
			}
			s = start(org)
			request(signed(name, now, "42"), 204)
			request(signed(name, now, "42"), 204)
			if attempts != 2 || got.Target != target || got.Provider != name || got.Text != "hello" || got.Sender != "user" || got.Delivery == "" {
				t.Fatal(attempts, got)
			}
			cfg.Deliver = nil
			s = start(org)
			request(signed(name, now, "42"), 204)
			request(signed(name, now, "42"), 204)
			events, err := client.Incoming(s, 0)
			if err != nil || len(events) != 1 || events[0].Event.Text != "hello" {
				t.Fatal(events, err)
			}
			if more, err := client.Incoming(s, events[0].ID); err != nil || len(more) != 0 {
				t.Fatal(more, err)
			}
			httpRelay := httptest.NewServer(s.host)
			defer httpRelay.Close()
			run := func(binary string, args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), filepath.Join(dir, binary), args...)
				cmd.Env = []string{"HOME=" + t.TempDir(), "CDROP_RELAY_URL=" + httpRelay.URL, "CDROP_RELAY_TOKEN=test"}
				raw, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatal(err, string(raw))
				}
				return string(raw)
			}
			if out := run("dispatch", name, "42", "other", "agent:triage", "0"); strings.Contains(out, "message") {
				t.Fatal(out)
			}
			if out := run("dispatch", name, "42", target, "agent:triage", "0"); !strings.Contains(out, "message") {
				t.Fatal(out)
			}
			sent, err := mail.List(s, mail.ListInput{})
			if err != nil || len(sent) != 1 || sent[0].To != "agent:triage" || !strings.Contains(sent[0].Body, "hello") {
				t.Fatal(sent, err)
			}
			if _, err := client.Reply(s, api.ReplyInput{ID: events[0].ID + 1, Text: "hello"}); err == nil {
				t.Fatal("replied to unknown event")
			}
			if out := run("cdrop", name, "reply", "--id", fmt.Sprint(events[0].ID), "--text", "hello", "--print-json"); !strings.Contains(out, "123") {
				t.Fatal(out)
			}
			if name == "slack" {
				request(signed(name, now, "missing-ts"), 204)
				noThread, err := client.Incoming(s, events[0].ID)
				if err != nil || len(noThread) != 1 {
					t.Fatal(noThread, err)
				}
				if _, err := client.Reply(s, api.ReplyInput{ID: noThread[0].ID, Text: "hello"}); err == nil {
					t.Fatal("threadless reply posted")
				}
				upstream.otherTeam = true
				callback(connect(), 409)
				if st, err := client.Status(s); err != nil || st.Account != "42" {
					t.Fatal("account changed without disconnect", st, err)
				}
			}
			pending := connect()
			if st, err := client.Disconnect(s); err != nil || st.Connected {
				t.Fatal(st, err)
			}
			callback(pending, 403)
			request(signed(name, now, "42"), 403)
			if _, err := client.Send(s, api.Message{Target: target, Text: "hello"}); err == nil {
				t.Fatal("sent after disconnect")
			}
			if name == "slack" {
				callback(connect(), 204)
				if rows, err := client.Incoming(s, 0); err != nil || len(rows) != 0 {
					t.Fatal("previous inbox visible", rows, err)
				}
				request(signed(name, now, "42"), 403)
				if _, err := client.Reply(s, api.ReplyInput{ID: events[0].ID, Text: "hello"}); err == nil {
					t.Fatal("old account reply accepted")
				}
			}
		})
	}
}
