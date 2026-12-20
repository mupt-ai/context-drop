package main

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/orgserver/orgtest"
)

const fakeHook = "https://hooks.slack.com/services/mock/only/test"

type mockSlack func(*http.Request) (*http.Response, error)

func (m mockSlack) RoundTrip(r *http.Request) (*http.Response, error) { return m(r) }

func TestSignupAlerts(t *testing.T) {
	for _, raw := range []string{"", "http://hooks.slack.com/services/test", "https://hooks.slack.com.example.org/services/test"} {
		if signupAlerts(raw, nil) != nil {
			t.Fatal("enabled without a secure Slack destination")
		}
	}
	t.Log("No secret: disabled")
	o, p := orgtest.NewAccounts(t)
	messages := make(chan string, 4)
	release := make(chan struct{})
	defer close(release)
	notify := signupAlerts(fakeHook, mockSlack(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		if r.Method != "POST" || r.URL.String() != fakeHook || r.Header.Get("Content-Type") != "application/json" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || body["channel"] != nil ||
			body["mrkdwn"] != false || body["link_names"] != false {
			t.Error("unexpected webhook request")
		}
		text, _ := body["text"].(string)
		messages <- text
		select {
		case <-release:
		case <-r.Context().Done():
			t.Error("sign-in waited for webhook timeout")
		}
		return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
	}))
	var calls atomic.Int32
	o.Server.OnSignup = func(email string) { calls.Add(1); notify(email) }
	who := logintest.Person{ID: "101", Email: "User@Example.com", Verified: true}
	_, user := orgtest.SignInAs(t, o, p, who)
	t.Logf("Verified OAuth: session active for %s", user.Email)
	select {
	case msg := <-messages:
		if msg != "BANG! user@example.com signed up on Context Drop" {
			t.Fatalf("unexpected message %q", msg)
		}
		t.Log("Mock Slack:", msg)
	case <-time.After(2 * time.Second):
		t.Fatal("missing alert")
	}
	orgtest.SignInAs(t, o, p, who)
	b := orgtest.NewBrowser(t, o.Srv.URL)
	b.SignIn("google", "/")
	if got := b.Me().User; got == nil || got.ID != user.ID || calls.Load() != 1 {
		t.Fatal("returning user or provider link triggered an alert")
	}
	t.Logf("Repeat login + provider link: %d alert total", calls.Load())
}

func TestSignupEscaping(t *testing.T) {
	got := make(chan string, 1)
	notify := signupAlerts(fakeHook, mockSlack(func(r *http.Request) (*http.Response, error) {
		var body struct{ Text string }
		json.NewDecoder(r.Body).Decode(&body)
		got <- body.Text
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	}))
	notify("<!channel>&<@U123>@example.com")
	select {
	case text := <-got:
		if text != "BANG! &lt;!channel&gt;&amp;&lt;@U123&gt;@example.com signed up on Context Drop" {
			t.Fatal(text)
		}
	case <-time.After(time.Second):
		t.Fatal("no message")
	}
}
