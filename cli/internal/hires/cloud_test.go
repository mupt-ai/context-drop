package hires

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
)

// Round-trip through JSON like the store, including the lock on updates.
type cloudTestHost struct {
	corehost.CoreHost
	mu       sync.Mutex
	data     []byte
	provider extensionapi.CloudProvider
}

func (h *cloudTestHost) Get(_, _ string, v any) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return true, json.Unmarshal(h.data, v)
}

func (h *cloudTestHost) Update(_ context.Context, _, _ string, v any, fn func() error) error {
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

func (h *cloudTestHost) CloudProviders(string) map[string]extensionapi.CloudProvider {
	return map[string]extensionapi.CloudProvider{"demo": h.provider}
}

type demoProvider struct {
	extensionapi.CloudProvider
	fail     bool
	status   string
	scope    extensionapi.CloudScope
	messages []extensionapi.CloudMessage
}

func (p *demoProvider) StartCloud(ctx context.Context, a extensionapi.CloudScope, name, prompt string) (extensionapi.CloudAgent, error) {
	p.scope = a
	return extensionapi.CloudAgent{ID: "job"}, p.SendCloud(ctx, a, "job", prompt)
}

func (p *demoProvider) SendCloud(_ context.Context, a extensionapi.CloudScope, id, text string) error {
	if p.fail {
		return errors.New("failed send")
	}
	p.messages = append(p.messages, extensionapi.CloudMessage{Role: "user", Text: text}, extensionapi.CloudMessage{Role: "assistant", Text: "done"})
	return nil
}

func (p *demoProvider) ReadCloud(_ context.Context, a extensionapi.CloudScope, id string) (extensionapi.CloudAgent, []extensionapi.CloudMessage, error) {
	return extensionapi.CloudAgent{Status: p.status}, p.messages, nil
}

func TestHireCloudWithoutMachine(t *testing.T) {
	p := &demoProvider{}
	e := &Ext{host: &cloudTestHost{data: []byte(`{}`), provider: p}}
	h := hire{Name: "ops", Session: newSession()}
	r := runner{e: e, org: "lab", name: h.Name, session: h.Session}
	ctx := context.Background()
	const full = "cloud.demo/job"
	call := func(name, args string, want bool) {
		t.Helper()
		text, err := e.call(ctx, "", r.org, h, tool{Tool: name, Args: json.RawMessage(args)})
		if (err == nil) != want {
			t.Fatalf("%s: %s %v", name, text, err)
		}
	}
	const start = `{"harness":"demo","name":"Fix Tests","prompt":"fix"}`
	if _, handled, _ := e.cloudTool(ctx, "lab", h, tool{Tool: "start_agent", Args: json.RawMessage(`{"harness":"claude"}`)}); handled {
		t.Fatal("hijacked local start")
	}
	call("start_agent", start, false)
	h.OrgKeys = true
	h.Denied = []string{"start_agent"}
	call("start_agent", start, false)
	h.Denied = nil
	if err := e.change("lab", func(st *orgState) error { st.Agents[h.Name] = &h; return nil }); err != nil {
		t.Fatal(err)
	}
	call("start_agent", start, true)
	if p.scope.Actor != "hire:"+h.id("lab") {
		t.Fatal(p.scope)
	}
	const follow = `{"id":"cloud.demo/job","text":"fix"}`
	call("message_agent", follow, false)
	for i := range 2 {
		h, _ = r.get()
		w, ok := h.CloudWait[full]
		if !ok || w.After != 2*i {
			t.Fatal(w)
		}
		seen := map[string][32]byte{}
		p.status = "blocked"
		for range 2 {
			r.cloudReply(ctx, h, full, w, seen)
		}
		if current, _ := r.get(); current.CloudWait[full] != w {
			t.Fatal("blocked reply treated as final")
		}
		p.status = "idle"
		for range 3 {
			r.cloudReply(ctx, h, full, w, seen)
		}
		h, _ = r.get()
		if len(h.Pending) != i+1 || !strings.Contains(h.Pending[i].Text, "done") {
			t.Fatal(h.Pending)
		}
		if i == 0 {
			p.fail = true
			call("message_agent", follow, false)
			p.fail = false
			call("message_agent", follow, true)
		}
	}
	call("message_agent", follow, true)
	h, _ = r.get()
	p.status = "offline"
	p.messages = p.messages[:len(p.messages)-1]
	seen := map[string][32]byte{}
	for range 2 {
		r.cloudReply(ctx, h, full, h.CloudWait[full], seen)
	}
	if got, _ := r.get(); len(got.Pending) != 3 || !strings.Contains(got.Pending[2].Text, "ended without a reply") {
		t.Fatal(got.Pending)
	}
}
