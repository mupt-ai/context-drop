package hires

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/devin/devintest"
)

// Round-trip through JSON like the store, including the lock on a quota update.
type cloudHost struct {
	corehost.CoreHost
	mu           sync.Mutex
	data         []byte
	beforeUpdate func()
}

func (h *cloudHost) Get(_, _ string, v any) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return true, json.Unmarshal(h.data, v)
}
func (h *cloudHost) Update(_ context.Context, _, _ string, v any, fn func() error) error {
	if h.beforeUpdate != nil {
		h.beforeUpdate()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := json.Unmarshal(h.data, v); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	data, err := json.Marshal(v)
	if err == nil {
		h.data = data
	}
	return err
}
func (*cloudHost) Seal(s string) (string, error) {
	if s != "cog_secret" {
		return "", errors.New("unexpected key")
	}
	return "sealed", nil
}
func (*cloudHost) Unseal(s string) (string, error) {
	if s != "sealed" {
		return "", errors.New("not sealed")
	}
	return "cog_secret", nil
}

func newCloudTest(t *testing.T) (*Ext, *devintest.API, cloudSettings) {
	t.Helper()
	api := devintest.NewAPI(t)
	h := &cloudHost{data: []byte(`{}`)}
	e := &Ext{host: h, devinTestURL: api.URL}
	a := hire{Name: "ops", Session: newSession()}
	b := hire{Name: "other", Session: newSession()}
	if err := e.change("lab", func(st *orgState) error { st.Agents[a.Name] = &a; st.Agents[b.Name] = &b; return nil }); err != nil {
		t.Fatal(err)
	}
	return e, api, cloudSettings{OrgID: devintest.OrgID, APIKey: "cog_secret", Limit: 2, ACU: 7, Allowed: []string{a.id("lab")}}
}
func cloudRequest(t *testing.T, e *Ext, method string, in cloudSettings, want int) string {
	t.Helper()
	data, _ := json.Marshal(in)
	w := httptest.NewRecorder()
	e.webDevin(w, httptest.NewRequest(method, "/api/devin-cloud", bytes.NewReader(data)), extensionapi.WebCaller{Org: "lab", UserID: "owner", Owner: true})
	if w.Code != want || strings.Contains(w.Body.String(), "cog_secret") || strings.Contains(w.Body.String(), "sealed") {
		t.Fatalf("%s: %d, unexpected response or leaked credential", method, w.Code)
	}
	return w.Body.String()
}
func cloudCall(e *Ext, h hire, name, args string) (string, error) {
	return e.call(context.Background(), "", "lab", h, tool{Tool: name, Args: json.RawMessage(args)})
}

const cloudStart = `{"machine":"@devin","harness":"devin","name":"Fix CI","prompt":"fix CI"}`

func TestDevinCloudOwnerAndRevocation(t *testing.T) {
	e, api, in := newCloudTest(t)
	for _, c := range []extensionapi.WebCaller{{Org: "lab", Owner: true, Machine: "box"}, {Org: "lab", UserID: "person"}} {
		for _, method := range []string{"GET", "PUT", "DELETE"} {
			w := httptest.NewRecorder()
			e.webDevin(w, httptest.NewRequest(method, "/api/devin-cloud", nil), c)
			if w.Code != http.StatusForbidden {
				t.Fatal(w.Code)
			}
		}
	}
	invalid := in
	invalid.OrgID = "not-this-org"
	cloudRequest(t, e, "PUT", invalid, 422)
	invalid = in
	invalid.Limit = 0
	cloudRequest(t, e, "PUT", invalid, 400)
	cloudRequest(t, e, "PUT", in, 204)
	cloudRequest(t, e, "PUT", in, 409)
	if bytes.Contains(e.host.(*cloudHost).data, []byte(in.APIKey)) {
		t.Fatal("unsealed key in storage")
	}
	var saved cloudSettings
	if err := json.Unmarshal([]byte(cloudRequest(t, e, "GET", cloudSettings{}, 200)), &saved); err != nil || saved.ACU != 7 || len(saved.Allowed) != 1 || saved.APIKey != "" {
		t.Fatal("incorrect settings view")
	}
	h, _ := e.get("lab", "ops")
	other, _ := e.get("lab", "other")
	if _, err := cloudCall(e, other, "start_agent", cloudStart); !errors.Is(err, errCloudDenied) {
		t.Fatal(err)
	}
	saved.Allowed = nil
	cloudRequest(t, e, "PUT", saved, 204)
	if _, err := cloudCall(e, h, "start_agent", cloudStart); !errors.Is(err, errCloudDenied) {
		t.Fatal(err)
	}
	if api.Calls() != 2 {
		t.Fatalf("unexpected Devin calls: %d", api.Calls())
	}
	st, _ := e.all("lab")
	saved.Revision = st.Devin.Revision
	cloudRequest(t, e, "DELETE", saved, 204)
	st, _ = e.all("lab")
	if st.Devin.Sealed != "" || st.Devin.OrgID != "" {
		t.Fatal("credential retained")
	}
}

func TestDevinCloudWithoutAnyMachine(t *testing.T) {
	e, api, in := newCloudTest(t)
	cloudRequest(t, e, "PUT", in, 204)
	h, _ := e.get("lab", "ops")
	r := runner{e: e, org: "lab", name: h.Name, session: h.Session}
	call := func(name, args, contains string) {
		t.Helper()
		text, err := cloudCall(e, h, name, args)
		if err != nil || !strings.Contains(text, contains) {
			t.Fatalf("%s: %s %v", name, text, err)
		}
	}
	const target = `{"id":"@devin/devin-1"}`
	call("start_agent", cloudStart, "@devin/devin-1")
	call("list_agents", `{"machine":"@devin"}`, "Fix CI")
	call("read_agent", target, "done: fix CI")
	if api.MaxACU() != 7 {
		t.Fatal("session not capped")
	}
	if _, err := cloudCall(e, h, "read_agent", `{"id":"@devin/devin-2"}`); !errors.Is(err, errCloudDenied) {
		t.Fatal(err)
	}
	relay := func(want int, text string) {
		t.Helper()
		st, _ := e.all("lab")
		g := st.Agents[h.Name].Cloud
		seen := map[string][32]byte{}
		for i := range 4 {
			r.cloudReply(context.Background(), st.Devin, g.Grant, "devin-1", g.Sessions["devin-1"], seen)
			if got, _ := r.get(); i == 0 && len(got.Pending) != want-1 {
				t.Fatal("delivered on first idle poll")
			}
		}
		got, _ := r.get()
		if len(got.Pending) != want || !strings.Contains(got.Pending[want-1].Text, text) {
			t.Fatalf("pending %+v", got.Pending)
		}
	}
	relay(1, "done: fix CI")
	call("message_agent", `{"id":"@devin/devin-1","text":"test it"}`, "@devin/")
	relay(2, "done: test it")
	if _, err := cloudCall(e, h, "start_agent", cloudStart); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatal(err)
	}
	call("stop_agent", target, "Stopped")
	if status, _ := api.Status("devin-1"); status != "exit" {
		t.Fatal(status)
	}
}

func TestDevinCloudReadRevocationReleasesPending(t *testing.T) {
	e, _, in := newCloudTest(t)
	cloudRequest(t, e, "PUT", in, 204)
	h, _ := e.get("lab", "ops")
	if _, err := cloudCall(e, h, "start_agent", cloudStart); err != nil {
		t.Fatal(err)
	}
	if err := e.update("lab", "ops", func(c *hire) error { applyToolChanges(c, Settings{Deny: []string{"read_agent"}}, nil); return nil }); err != nil {
		t.Fatal(err)
	}
	h, _ = e.get("lab", "ops")
	if _, err := cloudCall(e, h, "message_agent", `{"id":"@devin/devin-1","text":"test it"}`); err != nil {
		t.Fatal(err)
	}
	h, _ = e.get("lab", "ops")
	if h.Cloud.Sessions["devin-1"].Pending != "" {
		t.Fatal("unexpected pending reply")
	}
}

func TestDevinCloudIgnoresOldTranscript(t *testing.T) {
	e, _, in := newCloudTest(t)
	cloudRequest(t, e, "PUT", in, 204)
	h, _ := e.get("lab", "ops")
	if _, err := cloudCall(e, h, "start_agent", cloudStart); err != nil {
		t.Fatal(err)
	}
	r := runner{e: e, org: "lab", name: h.Name, session: h.Session}
	st, _ := e.all("lab")
	g := st.Agents[h.Name].Cloud
	s := g.Sessions["devin-1"]
	s.After = 2
	seen := map[string][32]byte{}
	for range 3 {
		r.cloudReply(context.Background(), st.Devin, g.Grant, "devin-1", s, seen)
	}
	if got, _ := r.get(); len(got.Pending) != 0 {
		t.Fatal("stale reply delivered")
	}
}

func TestDevinCloudConcurrentQuota(t *testing.T) {
	e, _, in := newCloudTest(t)
	in.Limit = 1
	cloudRequest(t, e, "PUT", in, 204)
	h, _ := e.get("lab", "ops")
	done := make(chan error, 8)
	for range cap(done) {
		go func() { _, err := cloudCall(e, h, "start_agent", cloudStart); done <- err }()
	}
	success := 0
	for range cap(done) {
		if err := <-done; err == nil {
			success++
		} else if !strings.Contains(err.Error(), "limit") {
			t.Fatal(err)
		}
	}
	if success != 1 {
		t.Fatalf("%d successful launches", success)
	}
}

func TestDevinCloudConcurrentFollowUps(t *testing.T) {
	e, _, in := newCloudTest(t)
	cloudRequest(t, e, "PUT", in, 204)
	h, _ := e.get("lab", "ops")
	if _, err := cloudCall(e, h, "start_agent", cloudStart); err != nil {
		t.Fatal(err)
	}
	if err := e.update("lab", "ops", func(c *hire) error {
		c.Cloud.Sessions = map[string]cloudSession{"devin-1": {Name: "Fix CI"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Make both requests read the same snapshot before either reserves the session.
	var ready sync.WaitGroup
	ready.Add(2)
	e.host.(*cloudHost).beforeUpdate = func() { ready.Done(); ready.Wait() }
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := cloudCall(e, h, "message_agent", `{"id":"@devin/devin-1","text":"test it"}`)
			results <- err
		}()
	}
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, errAwaitingCloud) {
		t.Fatalf("follow-ups: %v, %v", a, b)
	}
}
