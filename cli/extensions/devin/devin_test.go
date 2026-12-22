package devin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
)

// Round-trip through JSON like the store, including the lock on a quota update.
type cloudHost struct {
	extensionapi.Host
	mu        sync.Mutex
	data      []byte
	failCache bool
}

func (h *cloudHost) Get(_, _ string, v any) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return true, json.Unmarshal(h.data, v)
}

func (h *cloudHost) Update(_ context.Context, _, _ string, v any, fn func() error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := json.Unmarshal(h.data, v); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	if h.failCache {
		var old state
		_ = json.Unmarshal(h.data, &old)
		if old.Used == v.(*state).Used {
			return errors.New("cache unavailable")
		}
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

func TestCloudLifecycle(t *testing.T) {
	ctx := context.Background()
	h := &cloudHost{data: []byte(`{}`)}
	var created, deleted, sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cog_secret" {
			t.Error("authentication")
			w.WriteHeader(401)
			return
		}
		const base = "/v3/organizations/org-demo/sessions"
		switch r.Method + " " + r.URL.Path {
		case "GET " + base:
			w.Write([]byte(`{"items":[]}`))
		case "POST " + base:
			var input struct {
				Max           int `json:"max_acu_limit"`
				Title, Prompt string
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil || input.Max != acuLimit || input.Prompt != "fix" || input.Title != "Fix CI" {
				t.Error("bad create")
			}
			created.Add(1)
			w.Write([]byte(`{"session_id":"devin-1"}`))
		case "GET " + base + "/devin-1":
			w.Write([]byte(`{"status":"running","status_detail":"waiting_for_approval"}`))
		case "GET " + base + "/devin-1/messages":
			w.Write([]byte(`{"items":[{"source":"user","message":"fix"},{"source":"devin","message":"done"}]}`))
		case "POST " + base + "/devin-1/messages":
			sent.Add(1)
		case "DELETE " + base + "/devin-1":
			deleted.Add(1)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	e := &Ext{host: h, base: srv.URL}
	a := extensionapi.CloudScope{Org: "lab", Actor: "hire:one"}
	other := extensionapi.CloudScope{Org: "lab", Actor: "hire:two"}
	v := e.Summary(ctx, a.Org)
	if v.Connected || len(v.Form) != 2 || !v.Form[1].Secret || !v.FormRefreshes {
		t.Fatal(v)
	}
	connect := func() {
		if err := e.SetupForm(ctx, a.Org, "owner", map[string]string{"org_id": "org-demo", "api_key": "cog_secret"}); err != nil {
			t.Fatal(err)
		}
	}
	connect()
	if bytes.Contains(h.data, []byte("cog_secret")) || !e.Summary(ctx, a.Org).Connected {
		t.Fatal("connection not sealed")
	}
	agent, err := e.StartCloud(ctx, a, "Fix CI", "fix")
	if err != nil {
		t.Fatal(err)
	}
	if rows, _ := e.ListCloud(ctx, other); len(rows) > 0 {
		t.Fatal(rows)
	}
	if _, _, err = e.ReadCloud(ctx, other, agent.ID); err == nil || e.SendCloud(ctx, other, agent.ID, "send") == nil || e.StopCloud(ctx, other, agent.ID, true) == nil {
		t.Fatal("cross actor")
	}
	h.failCache = true
	if _, msgs, err := e.ReadCloud(ctx, a, agent.ID); err != nil || len(msgs) != 2 || msgs[1].Role != "assistant" {
		t.Fatal(msgs, err)
	}
	if e.SendCloud(ctx, a, agent.ID, "test") != nil || sent.Load() != 1 {
		t.Fatal("send")
	}
	h.failCache = false
	if e.StopCloud(ctx, a, agent.ID, false) == nil || e.StopCloud(ctx, a, agent.ID, true) != nil || deleted.Load() != 1 {
		t.Fatal("stop")
	}
	if rows, _ := e.ListCloud(ctx, a); len(rows) != 0 {
		t.Fatal(rows)
	}
	if _, err = e.Disconnect(ctx, a.Org); err != nil {
		t.Fatal(err)
	}
	connect()
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = e.StartCloud(ctx, other, "Fix CI", "fix") }()
	}
	wg.Wait()
	if created.Load()+sent.Load() != promptLimit {
		t.Fatal("prompt quota", created.Load(), sent.Load())
	}
}
