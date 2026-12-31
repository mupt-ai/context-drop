package server_test

import (
	"context"
	perms "contextdrop.dev/context-drop/mods/permissions/api"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/e2e/internal/harness"
	hires "contextdrop.dev/context-drop/mods/hires/api"
	mail "contextdrop.dev/context-drop/mods/messages/api"
	"contextdrop.dev/context-drop/sdk"
)

func testHireTools(t *testing.T, origin string, call func(string, any, any)) {
	bin := harness.Build(t, "../../cmd/cdrop-hire-worker")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	create := func(name string) (hires.Hire, string) {
		var h hires.Hire
		call("hires.create", hires.CreateInput{Name: name, Model: name}, &h)
		var key string
		call("hires.workerKey", hires.ByID{ID: h.ID}, &key)
		return h, key
	}
	parent, key := create("planner")
	child, second := create("editor")
	call("hires.delegate", hires.DelegateInput{ID: child.ID, Principal: parent.Agent}, new(hires.Hire))
	grants := []hires.Grant{{Sender: parent.Owner, Method: "hires.send", Target: child.ID}, {Sender: parent.Owner, Method: "messages.send", Target: parent.Owner}}
	call("hires.setTools", hires.SetToolsInput{ID: parent.ID, Tools: grants}, new([]hires.Grant))
	c, err := sdk.New(origin, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mail.Send(c.Invoker(ctx), mail.SendInput{To: parent.Owner, Body: "outside tool"}); err == nil {
		t.Fatal("direct worker mail accepted")
	}
	if _, err := hires.Send(c.Invoker(ctx), hires.SendInput{ID: child.ID, Text: "outside tool"}); err == nil {
		t.Fatal("direct worker delegation accepted")
	}
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string
			Messages []struct{ Content string }
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) < 2 {
			t.Error("invalid model request")
			return
		}
		for _, m := range req.Messages {
			if strings.Contains(m.Content, key) || strings.Contains(m.Content, second) {
				t.Error("worker credential disclosed")
				return
			}
		}
		var answer any
		switch n := calls.Add(1); n {
		case 1:
			if req.Model != "planner" || !strings.Contains(req.Messages[1].Content, child.ID) {
				t.Error("missing delegated grant")
			}
			answer = map[string]string{"method": "hires.send", "target": child.ID, "text": "edit"}
		case 2:
			if req.Model != "editor" || strings.Contains(req.Messages[1].Content, "tools") || !strings.Contains(req.Messages[1].Content, "edit") {
				t.Error("unexpected child request")
			}
			answer = map[string]string{"reply": "edited", "memory": "editor note"}
		case 3:
			if req.Model != "planner" || !strings.Contains(req.Messages[len(req.Messages)-1].Content, "edited") {
				t.Error("missing child result")
			}
			answer = map[string]string{"method": "messages.send", "target": parent.Owner, "text": "delivered edit"}
		case 4:
			if req.Model != "planner" || !strings.Contains(req.Messages[len(req.Messages)-1].Content, "sent") {
				t.Error("missing mail receipt")
			}
			answer = map[string]string{"reply": "done", "memory": "private note"}
		default:
			t.Error("extra model call")
			return
		}
		b, _ := json.Marshal(answer)
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(b)}}}})
	}))
	defer model.Close()
	launch := func(h hires.Hire, k string) {
		cmd := exec.CommandContext(ctx, filepath.Join(bin, "cdrop-hire-worker"))
		cmd.Env = []string{"SERVER_URL=" + origin, "HIRE_ID=" + h.ID, "HIRE_WORKER_KEY=" + k, "HIRE_MODEL=" + h.Model, "HIRE_MODEL_URL=" + model.URL}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cancel(); cmd.Wait() })
	}
	launch(parent, key)
	launch(child, second)
	call("hires.send", hires.SendInput{ID: parent.ID, Text: "ask editor"}, new(hires.Turn))
	var a hires.Activity
	for {
		call("hires.activity", hires.ActivityInput{ID: parent.ID, Sequence: 1}, &a)
		if a.Turn.Status == "failed" || a.Turn.Status == "completed" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("timeout", a, calls.Load())
		case <-time.After(75 * time.Millisecond):
		}
	}
	if a.Turn.Reply != "done" || len(a.Steps) != 2 || a.Steps[0].Status != "completed" || a.Steps[1].Status != "sent" || calls.Load() != 4 {
		t.Fatal(a, calls.Load())
	}
	var inbox []mail.Message
	call("messages.inbox", mail.ListInput{}, &inbox)
	for _, m := range inbox {
		if m.ID == a.Steps[1].Receipt && m.Body == "delivered edit" && m.From == parent.Agent && m.Invoker == "hires" {
			call("messages.read", mail.ByID{ID: m.ID}, new(mail.Message))
			return
		}
	}
	t.Fatal("missing attributed delivery", inbox)
}

// The hire owner's resource grant and organization method permission are
// independent. Neither a direct worker call nor a different installation works.
func testProviderHire(t *testing.T, origin string, call func(string, any, any), event int64, posting <-chan struct{}, releasePost chan<- struct{}) {
	var h hires.Hire
	call("hires.create", hires.CreateInput{Name: "reader", Model: "offline"}, &h)
	var key string
	call("hires.workerKey", hires.ByID{ID: h.ID}, &key)
	c, err := sdk.New(origin, key)
	if err != nil {
		t.Fatal(err)
	}
	worker := c.Invoker(t.Context())
	run := func(method, target, text string, ok bool) {
		t.Helper()
		call("hires.setTools", hires.SetToolsInput{ID: h.ID, Tools: []hires.Grant{{Sender: h.Owner, Method: method, Target: target}}}, new([]hires.Grant))
		call("hires.send", hires.SendInput{ID: h.ID, Text: "run"}, new(hires.Turn))
		work, err := hires.Claim(worker, h.ID)
		if err != nil {
			t.Fatal(err)
		}
		out, err := hires.Tool(worker, hires.ToolInput{ID: h.ID, Lease: work.Lease, Method: method, Target: target, Text: text})
		if ok != (err == nil) {
			t.Fatal(method, target, out, err)
		}
		if target == "T/C429" || target == "T/C502" || target == "T/CTIMEOUT" {
			if out.Status != "read_failed" || out.Text != "Read temporarily unavailable." {
				t.Fatal(out)
			}
		} else if ok && (text == "" && !strings.Contains(out.Text, "offline response") || text != "" && out.Text != "222") {
			t.Fatal(out)
		}
		if _, err = hires.Finish(worker, hires.FinishInput{ID: h.ID, Lease: work.Lease, Failed: true}); err != nil {
			t.Fatal(err)
		}
	}
	run("slack.history", "T/C", "", false)
	call("permissions.define", perms.Role{Name: "hire_slack", Scopes: []perms.Scope{{Action: "invoke", Name: "slack.history"}, {Action: "invoke", Name: "slack.reply_to"}}}, new(perms.Role))
	call("permissions.grant", perms.GrantInput{Principal: h.Agent, Role: "hire_slack"}, new(perms.Assignment))
	if _, err = c.Invoke(t.Context(), "slack.history", map[string]string{"target": "C"}); err == nil {
		t.Fatal("direct history read accepted")
	}
	run("slack.history", "OTHER/C", "", false)
	run("slack.history", "T/C403", "", false)
	run("slack.history", "T/C429", "", true)
	run("slack.history", "T/C502", "", true)
	run("slack.history", "T/CTIMEOUT", "", true)
	run("slack.history", "T/C", "", true)
	id := strconv.FormatInt(event, 10)
	run("slack.reply_to", "T/C2@"+id, "response", false)
	run("slack.reply_to", "T/C@"+id, "response", true)
	// Rotate after the provider receives the post but before saving its receipt.
	// No new worker request may reactivate the caller before the assertion.
	call("hires.send", hires.SendInput{ID: h.ID, Text: "rotate"}, new(hires.Turn))
	work, err := hires.Claim(worker, h.ID)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := hires.Tool(worker, hires.ToolInput{ID: h.ID, Lease: work.Lease, Method: "slack.reply_to", Target: "T/C@" + id, Text: "rotate"})
		done <- err
	}()
	func() {
		defer close(releasePost)
		select {
		case <-posting:
		case err := <-done:
			t.Fatal("tool ended before post", err)
		case <-time.After(5 * time.Second):
			t.Fatal("post stalled")
		}
		digest := sha256.Sum256([]byte(key))
		call("hires.rotateWorkerKey", hires.RotateWorkerKeyInput{ID: h.ID, CurrentDigest: base64.RawURLEncoding.EncodeToString(digest[:])}, new(string))
	}()
	if err := <-done; err != nil {
		t.Fatal("rotation interrupted receipt", err)
	}
	var activity hires.Activity
	call("hires.activity", hires.ActivityInput{ID: h.ID, Sequence: work.Turn.Sequence}, &activity)
	if len(activity.Steps) != 1 || activity.Steps[0].Receipt != "222" {
		t.Fatal(activity)
	}
	if _, err := c.Discover(t.Context()); !errors.Is(err, sdk.ErrUnauthorized) {
		t.Fatal("old key still active", err)
	}
	call("hires.fire", hires.ByID{ID: h.ID}, new(hires.Hire))
}

type readTimeoutFixture struct{}

func (readTimeoutFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/api/conversations.history" && r.URL.Query().Get("channel") == "CTIMEOUT" {
		return nil, context.DeadlineExceeded
	}
	return http.DefaultTransport.RoundTrip(r)
}
