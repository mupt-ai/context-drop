package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/plugin"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/mods"
)

type pluginTestExt struct {
	*fakeExt
	calls []sdk.Caller
}

func (e *pluginTestExt) CallTool(ctx context.Context, c sdk.Caller, name string, args json.RawMessage) (string, error) {
	e.calls = append(e.calls, c)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return name + " " + string(args), nil
}

func TestExtensionPlugin(t *testing.T) {
	s := newOrg(t).server
	e := &pluginTestExt{fakeExt: newFakeExt("demo", "Demo")}
	e.connected["acme"] = true
	m := e.Manifest()
	m.Tools = []sdk.ToolSpec{{Name: "demo_read", Description: "Read", Capability: "demo:read", Audience: []sdk.ToolAudience{sdk.AudienceAgents, sdk.AudienceHires}}}
	if err := s.registry().Register("acme", sdk.NewLocalBinding(e, &m)); err != nil {
		t.Fatal(err)
	}
	var events []plugin.Event
	s.PluginEvent = func(ev plugin.Event) { events = append(events, ev) }
	checkEvent := func(actor string) {
		t.Helper()
		if len(events) != 1 || events[0].Org != "acme" || events[0].Actor != actor || events[0].Plugin != "extensions" || events[0].Action != "call" || events[0].Name != "called" {
			t.Fatalf("unexpected events %+v", events)
		}
		events = nil
	}
	machine := caller{org: "acme", machine: "laptop"}
	w := httptest.NewRecorder()
	s.handleExtensionsCatalog(w, httptest.NewRequest(http.MethodPost, "/", nil), machine)
	var catalog agentapi.ExtensionCatalog
	if json.Unmarshal(w.Body.Bytes(), &catalog) != nil || len(catalog.Tools) != 1 || catalog.Tools[0].Tool.Name != "demo_read" {
		t.Fatalf("catalog %s", w.Body)
	}

	call := func(ctx context.Context, c caller, status int) {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(`{"agent":"cc-00000001","org":"acme","machine":"fake","args":{"id":1}}`))
		r.SetPathValue("tool", "demo_read")
		w := httptest.NewRecorder()
		s.handleExtensionToolCall(w, r, c)
		if w.Code != status {
			t.Fatalf("got %d %s, want %d", w.Code, w.Body, status)
		}
	}
	ctx := t.Context()
	mod := caller{org: "acme", mod: &mods.Grant{Mod: "reader", OriginMachine: "desktop"}}
	call(ctx, caller{org: "other", machine: "laptop"}, http.StatusNotFound)
	call(ctx, mod, http.StatusForbidden)
	hire := sdk.NewCaller("acme", hireapi.Machine("ops"), "", nil)
	other := hire
	other.Org = "other"
	h := host{s: s}
	if _, err := h.CallExtensionTool(ctx, "acme", other, "demo_read", nil); err == nil {
		t.Fatal("accepted mismatched org")
	}
	if len(e.calls) != 0 || len(events) != 0 {
		t.Fatal("denied request dispatched")
	}

	call(ctx, machine, http.StatusOK)
	checkEvent("laptop")
	if c := e.calls[0]; c.Org != "acme" || c.Machine != "laptop" || c.ReplyTo != "laptop/cc-00000001" {
		t.Fatalf("machine caller %+v", c)
	}
	mod.mod.Can = map[string]bool{"demo:read": true}
	call(ctx, mod, http.StatusOK)
	checkEvent("mod reader")
	if c := e.calls[1]; c.Mod != "reader" || c.OriginMachine != "desktop" || c.ReplyTo != "" || !c.May("demo:read") {
		t.Fatalf("mod caller %+v", c)
	}

	out, err := h.CallExtensionTool(ctx, "acme", hire, "demo_read", json.RawMessage(`{"id":2}`))
	if err != nil || out != `demo_read {"id":2}` {
		t.Fatalf("hire got %q, %v", out, err)
	}
	checkEvent(hire.Machine)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	call(cancelled, machine, http.StatusUnprocessableEntity)
	if len(events) != 0 {
		t.Fatalf("failed call emitted %+v", events)
	}

	// A refresh after authorization must not redirect the approved call.
	bt, ok := s.registry().FindTool("acme", "demo_read", "")
	if !ok || !mayCall(httptest.NewRecorder(), bt.Binding, machine) {
		t.Fatal("tool unavailable")
	}
	s.registry().Unregister("acme", "demo")
	if _, err := s.callBoundTool(ctx, machine.ext(), bt, nil); err != nil {
		t.Fatal(err)
	}
	checkEvent("laptop")
}
