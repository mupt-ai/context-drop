package extensions_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensions"
	"contextdrop.dev/context-drop/extensions/github"
	"contextdrop.dev/context-drop/extensions/linear"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/modkit"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

// fixture runs real mod handlers with private in-memory storage and no network.
type fixture struct {
	context.Context
	t        *testing.T
	mod      modkit.Definition
	sealed   []byte
	event    extensions.Incoming
	requests []request
	log      *logTransport
}
type request struct{ method, path, auth, contains, response string }

func (f *fixture) Self() modkit.Identity {
	return modkit.Identity{ID: f.mod.Name, Namespace: "test", Provider: true}
}
func (f *fixture) Caller() modkit.Identity {
	return modkit.Identity{ID: "person:fixture", Namespace: "test"}
}
func (f *fixture) Invoker() modkit.Identity              { return f.Caller() }
func (f *fixture) Logger() *slog.Logger                  { return slog.Default() }
func (f *fixture) Publish(string, json.RawMessage) error { panic("unexpected publish") }
func (f *fixture) Invoke(name string, in json.RawMessage) (json.RawMessage, error) {
	var s storage.Statement
	if name != storage.QueryMethod || json.Unmarshal(in, &s) != nil {
		f.t.Fatal(name)
	}
	switch s.Name {
	case "beginOAuth":
		return []byte("[]"), nil
	case "consume":
		return []byte(`["person:fixture"]`), nil
	case "load":
		if f.sealed != nil {
			return json.Marshal([]map[string]any{{"sealed": f.sealed, "generation": "fixture"}})
		}
	case "save":
		var data struct{ Sealed []byte }
		if json.Unmarshal(s.Args, &data) != nil || len(data.Sealed) == 0 {
			f.t.Fatal("missing installation")
		}
		f.sealed = data.Sealed
	case "receive":
		var in struct{ Payload extensions.Incoming }
		if json.Unmarshal(s.Args, &in) != nil {
			f.t.Fatal("invalid event")
		}
		f.event = in.Payload
		return []byte("[true]"), nil
	case "event":
		return json.Marshal([]extensions.Incoming{f.event})
	default:
		f.t.Fatal(s.Name)
	}
	return []byte("[]"), nil
}
func (f *fixture) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "fixture.invalid" || len(f.requests) == 0 {
		f.t.Fatalf("unexpected request %v", r.URL)
	}
	expected := f.requests[0]
	f.requests = f.requests[1:]
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	if r.Method != expected.method || r.URL.RequestURI() != expected.path || r.Header.Get("Authorization") != expected.auth || !strings.Contains(string(body), expected.contains) {
		f.t.Fatalf("request mismatch %s %s %s", r.Method, r.URL, body)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(expected.response))}, nil
}
func newFixture(t *testing.T, name string, reactions bool) *fixture {
	f := &fixture{Context: context.Background(), t: t}
	cfg := extensions.Config{Transport: f, APIURL: "https://fixture.invalid", TokenURL: "https://fixture.invalid/token", AuthorizeURL: "https://fixture.invalid/auth", SlackReactions: reactions, Key: make([]byte, 32), WebhookSecret: "synthetic"}
	switch name {
	case "slack":
		f.mod = slack.Mod(cfg)
	case "linear":
		f.mod = linear.Mod(cfg)
	case "github":
		f.log = &logTransport{f: f}
		cfg.Transport = f.log
		f.mod = github.Mod(cfg, func(context.Context) (string, error) { return "app", nil })
	}
	if _, err := modkit.Define(f.mod); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if len(f.requests) != 0 {
			t.Errorf("%d missing requests", len(f.requests))
		}
	})
	return f
}
func (f *fixture) call(method, in string) string {
	f.t.Helper()
	b, err := f.mod.Methods[method].Run(f, []byte(in))
	if err != nil {
		f.t.Fatal(method, err)
	}
	return string(b)
}
func (f *fixture) reject(method, in string) {
	f.t.Helper()
	if _, err := f.mod.Methods[method].Run(f, []byte(in)); err == nil {
		f.t.Fatal("accepted", method, in)
	}
}
func (f *fixture) route(r *http.Request, want int) {
	f.t.Helper()
	for _, route := range f.mod.Routes {
		if route.Path == r.URL.Path {
			w := httptest.NewRecorder()
			route.Handler(f, w, r)
			if w.Code != want {
				f.t.Fatal(r.URL, w.Code)
			}
			return
		}
	}
	f.t.Fatal("missing route")
}
func (f *fixture) install(response string, extra ...request) {
	f.requests = append([]request{{"POST", "/token", "", "grant_type=authorization_code", response}}, extra...)
	f.route(httptest.NewRequest("GET", "/oauth?state=test&code=test&installation_id=42", nil), 204)
}
func sign(body string) string {
	mac := hmac.New(sha256.New, []byte("synthetic"))
	io.WriteString(mac, body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestSlackConsentAndTarget(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		f := newFixture(t, "slack", enabled)
		var auth struct{ URL string }
		if json.Unmarshal([]byte(f.call("connect", "{}")), &auth) != nil {
			t.Fatal("connect")
		}
		u, err := url.Parse(auth.URL)
		if err != nil || strings.Contains(u.Query().Get("scope"), "reactions:write") != enabled || (f.mod.Methods["react"].Run != nil) != enabled {
			t.Fatal("reaction consent")
		}
		if !enabled {
			continue
		}
		f.install(`{"ok":true,"access_token":"bot","team":{"id":"T"},"bot_user_id":"B"}`)
		body := `{"team_id":"T","event_id":"E","type":"event_callback","event":{"type":"reaction_added","reaction":"eyes","user":"U","item":{"type":"message","channel":"C1","ts":"17.001"}}}`
		r := httptest.NewRequest("POST", "/webhook", strings.NewReader(body))
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		r.Header.Set("X-Slack-Request-Timestamp", ts)
		r.Header.Set("X-Slack-Signature", "v0="+sign("v0:"+ts+":"+body))
		f.route(r, 204)
		if f.event.Kind != "reaction_added" || f.event.Target != "C1" || f.event.Thread != "17.001" || f.event.Text != "eyes" {
			t.Fatal(f.event)
		}
		f.reject("reply_to", `{"target":"C2","id":1,"text":"no"}`)
		f.reject("react", `{"target":"#general","ts":"1","emoji":"eyes"}`)
		f.reject("events", `{"target":"","after":0}`)
		f.requests = []request{
			{"GET", "/conversations.replies?channel=C1&limit=15&ts=17.001", "Bearer bot", "", `{"ok":true,"messages":[{"ts":"17.001","text":"original"}]}`},
			{"POST", "/reactions.add", "Bearer bot", `"timestamp":"17.001"`, `{"ok":false,"error":"already_reacted"}`},
			{"POST", "/chat.postMessage", "Bearer bot", `"thread_ts":"17.001"`, `{"ok":true,"ts":"18"}`},
		}
		if !strings.Contains(f.call("history", `{"target":"C1","thread":"17.001"}`), "original") {
			t.Fatal("missing message")
		}
		f.call("react", `{"target":"C1","ts":"17.001","emoji":"eyes"}`)
		f.call("reply_to", `{"target":"C1","id":1,"text":"ack"}`)
	}
}

func TestLinearRotatingRefresh(t *testing.T) {
	f := newFixture(t, "linear", false)
	f.install(`{"access_token":"first","refresh_token":"old","expires_in":1}`, request{"POST", "/", "Bearer first", "viewer", `{"data":{"viewer":{"id":"B"},"organization":{"id":"org"}}}`})
	for i, pair := range [][2]string{{"old", "rotated"}, {"rotated", "last"}} {
		f.requests = []request{
			{"POST", "/token", "", "refresh_token=" + pair[0], fmt.Sprintf(`{"access_token":"fresh%d","refresh_token":%q,"expires_in":1}`, i, pair[1])},
			{"POST", "/", fmt.Sprintf("Bearer fresh%d", i), `"id":"issue"`, `{"data":{"issue":{"id":"issue","comments":{"nodes":[{"id":"c","body":"reply"}]}}}}`},
		}
		if !strings.Contains(f.call("details", `{"target":"issue"}`), "reply") {
			t.Fatal("missing comments")
		}
	}
}

func githubFixture(t *testing.T) *fixture {
	f := newFixture(t, "github", false)
	f.install(`{"access_token":"user"}`,
		request{"GET", "/app/installations/42", "Bearer app", "", `{"account":{"type":"User","login":"org"}}`},
		request{"GET", "/user/installations/42/repositories?per_page=1", "Bearer user", "", `{}`},
		request{"GET", "/user", "Bearer user", "", `{"login":"org"}`})
	return f
}

func TestGitHubScopedTools(t *testing.T) {
	f := githubFixture(t)
	f.reject("read_pr", `{"target":"other/repo#7"}`)
	f.reject("read_file", `{"target":"org/repo","path":"../x","ref":"main"}`)
	f.reject("list", `{"target":"org/repo","kind":"../secrets"}`)
	f.reject("rerun_failed_ci", `{"target":"org/repo","run_id":0}`)
	mint := request{"POST", "/app/installations/42/access_tokens", "Bearer app", `"permissions":{"pull_requests":"read"},"repositories":["repo"]`, `{"token":"scoped"}`}
	f.requests = []request{mint, {"GET", "/repos/org/repo/pulls/7", "Bearer scoped", "", `{"number":7,"head":{"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`}, {"GET", "/repos/org/repo/pulls/7/reviews?per_page=20", "Bearer scoped", "", `[]`}}
	f.call("read_pr", `{"target":"org/repo#7"}`)
	mint.contains = `"pull_requests":"write"`
	f.requests = []request{mint, {"GET", "/repos/org/repo/pulls/7", "Bearer scoped", "", `{"number":7,"state":"open","head":{"sha":"changed"}}`}}
	f.reject("close_pr", `{"target":"org/repo#7","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`)
	sha := strings.Repeat("a", 40)
	input := fmt.Sprintf(`{"target":"org/repo#7","sha":%q}`, sha)
	open := request{"GET", "/repos/org/repo/pulls/7", "Bearer scoped", "", fmt.Sprintf(`{"number":7,"state":"open","node_id":"P","head":{"sha":%q,"ref":"feature","repo":{"full_name":"org/repo"}}}`, sha)}
	f.requests = []request{mint, open, {"PATCH", "/repos/org/repo/pulls/7", "Bearer scoped", `{"state":"closed"}`, `{"state":"closed"}`}}
	f.call("close_pr", input)
	mint.contains = `"permissions":{"contents":"write","pull_requests":"write"}`
	for _, protected := range []bool{true, false} {
		f.requests = []request{mint, open, {"GET", "/repos/org/repo", "Bearer scoped", "", `{"default_branch":"main"}`}, {"GET", "/repos/org/repo/branches/feature", "Bearer scoped", "", fmt.Sprintf(`{"name":"feature","protected":%t}`, protected)}}
		if protected {
			f.reject("rebase_pr", input)
			continue
		}
		f.requests = append(f.requests, request{"POST", "/graphql", "Bearer scoped", "expectedHeadOid:$sha", `{"data":{"updatePullRequestBranch":{"pullRequest":{"id":"P"}}}}`})
		f.call("rebase_pr", input)
	}
	body := `{"action":"closed","installation":{"id":42},"repository":{"full_name":"org/repo"},"pull_request":{"number":7,"merged":true}}`
	r := httptest.NewRequest("POST", "/webhook", strings.NewReader(body))
	r.Header.Set("X-GitHub-Event", "pull_request")
	r.Header.Set("X-Hub-Signature-256", "sha256="+sign(body))
	f.route(r, 204)
	if f.event.Target != "org/repo#7" || f.event.Kind != "pull_request.merged" {
		t.Fatal(f.event)
	}
}
