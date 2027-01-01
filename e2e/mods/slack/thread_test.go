package slack_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/extensions"
	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/modkit"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Keep the real OAuth, sealed grant, relay schema and permissions paths, but
// retain just one installation in memory and never contact Slack.
func TestThreadAndReactionGrants(t *testing.T) {
	var saved []json.RawMessage
	store := modkit.Definition{Name: storage.Name, Version: "1.1.0", Methods: map[string]modkit.Method{
		"query": modkit.Handle("Private storage", func(_ modkit.Context, s storage.Statement) ([]json.RawMessage, error) {
			switch s.Name {
			case "consume":
				return []json.RawMessage{json.RawMessage(`"person:owner"`)}, nil
			case "save":
				saved = []json.RawMessage{s.Args}
			case "load":
				if saved != nil {
					return saved, nil
				}
			default:
				return nil, fmt.Errorf("unexpected statement %s", s.Name)
			}
			return []json.RawMessage{}, nil
		}),
	}}
	granted := "slack.thread"
	runtime := core.New(core.Config{
		Authenticate: func(context.Context, string) (core.Identity, error) {
			return core.Identity{Namespace: "test", ID: "person:reader"}, nil
		},
		Authorize: func(_ context.Context, _ core.Identity, a core.Access) bool {
			return a.Action != "invoke" || a.Name == storage.QueryMethod || a.Name == granted
		},
	})
	host := modkit.NewHost(runtime, "test")
	defer runtime.Close()
	defer host.Close()
	calls := 0
	fake := transport(func(r *http.Request) (*http.Response, error) {
		calls++
		var body string
		if r.URL.Host != "fixture.invalid" || (r.URL.Path != "/token" && r.Header.Get("Authorization") != "Bearer synthetic") {
			return nil, fmt.Errorf("unexpected destination or authorization")
		}
		switch r.Method + " " + r.URL.RequestURI() {
		case "POST /token":
			body = `{"ok":true,"access_token":"synthetic","team":{"id":"T"},"bot_user_id":"B"}`
		case "GET /conversations.replies?channel=C1&limit=15&ts=10.01":
			body = `{"ok":true,"messages":[{"ts":"10.01","text":"root"},{"ts":"11.02","thread_ts":"10.01","user":"U","text":"reply","files":["private"]}],"response_metadata":{"next_cursor":"a+b="}}`
		case "GET /conversations.replies?channel=C1&cursor=a%2Bb%3D&limit=15&ts=10.01":
			body = `{"ok":true,"messages":[{"ts":"12.03","thread_ts":"10.01","text":"more"}]}`
		case "GET /conversations.replies?channel=C1&limit=15&ts=20":
			body = `{"ok":true,"messages":[{"ts":"11.02","thread_ts":"10.01","text":"private"}]}`
		case "GET /reactions.get?channel=C1&timestamp=11.02":
			body = `{"ok":true,"type":"message","channel":"C1","message":{"ts":"11.02","text":"private","reactions":[{"name":"eyes","count":3,"users":["private"]}]}}`
		case "POST /reactions.add", "POST /reactions.remove":
			if (r.URL.Path == "/reactions.remove") != (granted == "slack.unreact") {
				return nil, fmt.Errorf("wrong reaction operation")
			}
			var args map[string]string
			if json.NewDecoder(r.Body).Decode(&args) != nil || args["channel"] != "C1" || args["timestamp"] != "11.02" || args["name"] != "eyes" {
				return nil, fmt.Errorf("wrong reaction target")
			}
			body = `{"ok":true}`
			if r.URL.Path == "/reactions.remove" {
				body = `{"ok":false,"error":"no_reaction"}`
			}
		default:
			t.Errorf("unexpected Slack request %s", r.URL)
			return nil, fmt.Errorf("unexpected request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	cfg := extensions.Config{ClientID: "fixture", ClientSecret: "fixture", WebhookSecret: "fixture", Key: make([]byte, 32), APIURL: "https://fixture.invalid", TokenURL: "https://fixture.invalid/token", AuthorizeURL: "https://fixture.invalid/start", RedirectURL: "https://fixture.invalid/slack/oauth", SlackReactions: true, Transport: fake}
	if err := host.Install(store, slack.Mod(cfg)); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	host.ServeHTTP(w, httptest.NewRequest("GET", "/slack/oauth?code=test&state=test", nil))
	if w.Code != 204 {
		t.Fatalf("install: %d", w.Code)
	}
	invoke := func(name, input string) core.Response {
		t.Helper()
		req := httptest.NewRequest("POST", "/invoke", strings.NewReader(fmt.Sprintf(`{"name":%q,"input":%s}`, name, input)))
		req.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		host.ServeHTTP(w, req)
		var out core.Response
		if json.Unmarshal(w.Body.Bytes(), &out) != nil || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("invalid or unfiltered %s response", name)
		}
		return out
	}
	const root = `{"account":"T","target":"C1","thread":"10.01"}`
	const reaction = `{"account":"T","target":"C1","ts":"11.02","emoji":"eyes"}`
	const target = `{"target":"C1","ts":"11.02"}`
	for name, input := range map[string]string{"slack.history": root, "slack.react": reaction, "slack.unreact": reaction, "slack.reactions": target} {
		if out := invoke(name, input); out.Error == nil || out.Error.Code != "denied" {
			t.Fatalf("thread grant allowed %s: %+v", name, out)
		}
	}
	for _, input := range []string{`{"target":"C1","thread":""}`, `{"account":"other","target":"C1","thread":"10.01"}`} {
		if invoke(granted, input).Error == nil {
			t.Fatal("accepted", input)
		}
	}
	if calls != 1 {
		t.Fatal("invalid or unauthorized request reached provider")
	}
	if out := invoke(granted, root); out.Error != nil || !strings.Contains(string(out.Result), `"cursor":"a+b="`) || !strings.Contains(string(out.Result), `"id":"11.02"`) {
		t.Fatal(out.Error, string(out.Result))
	}
	if out := invoke(granted, `{"target":"C1","thread":"10.01","cursor":"a+b="}`); out.Error != nil || !strings.Contains(string(out.Result), "more") {
		t.Fatal(out.Error, string(out.Result))
	}
	if invoke(granted, `{"target":"C1","thread":"20"}`).Error == nil || calls != 4 {
		t.Fatal("expected mismatched thread rejection after provider response")
	}
	granted = "slack.reactions"
	if out := invoke(granted, target); out.Error != nil || !strings.Contains(string(out.Result), `"count":3`) || !strings.Contains(string(out.Result), `"emoji":"eyes"`) {
		t.Fatal(out.Error, string(out.Result))
	}
	for _, name := range []string{"slack.react", "slack.unreact"} {
		granted = name
		before := calls
		if invoke(name, strings.Replace(reaction, `"T"`, `"other"`, 1)).Error == nil || calls != before {
			t.Fatal("workspace mismatch reached Slack")
		}
		if out := invoke(name, reaction); out.Error != nil || !strings.Contains(string(out.Result), `"id":"11.02"`) || calls != before+1 {
			t.Fatal(name, out.Error, string(out.Result))
		}
	}
}
