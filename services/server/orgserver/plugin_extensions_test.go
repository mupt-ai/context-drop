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
		if len(events) != 1 || events[0].Org != "acme" || events[0].Actor != actor || events[0].Plugin != "extension.demo" || events[0].Action != "demo_read" || events[0].Name != "called" {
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

func TestExtensionPluginsVisibility(t *testing.T) {
	s := newOrg(t).server
	remote := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("catalog called a remote extension")
	}))
	defer remote.Close()
	install := func(org, name string, tools ...sdk.ToolSpec) {
		t.Helper()
		m := sdk.Manifest{Name: name, Title: "Title " + name, Version: "1.0.0", APIVersion: sdk.ManifestAPIVersion,
			Commands: []sdk.CommandSpec{{Name: "inspect"}},
			Features: []sdk.Feature{sdk.FeatureTools, sdk.FeatureSummary, sdk.FeatureCommands},
			Tools:    tools, Description: "private description",
		}
		if err := s.store.PutOrgExtension(StoredOrgExtension{Org: org, Name: name, URL: remote.URL, Manifest: m, HostTokenHash: hash(org + name)}); err != nil {
			t.Fatal(err)
		}
	}
	read := sdk.ToolSpec{Name: "demo_read", Safe: true, Description: "private tool description", InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string","default":"private","examples":["private"]}},"required":["q"]}`)}
	install("acme", "first", read,
		sdk.ToolSpec{Name: "guarded", Safe: true, Description: "private", Capability: "demo:read"},
		sdk.ToolSpec{Name: "hire_only", Safe: true, Description: "private", Audience: []sdk.ToolAudience{sdk.AudienceHires}},
		sdk.ToolSpec{Name: "write", Description: "private"},
		sdk.ToolSpec{Name: "by_repo", Safe: true, Description: "private", RequiresRepos: true},
		sdk.ToolSpec{Name: "opt_in", Safe: true, Description: "private", DefaultDenied: true})
	install("acme", "second", read, sdk.ToolSpec{Name: "guarded", Safe: true, Description: "shadowed"})
	install("other", "elsewhere", read)
	// MCP servers may have the same name as an installed extension.
	if err := s.registry().RegisterServer("acme", s.newMCPBinding(mcpRow{Org: "acme", Name: "first", Title: "Private MCP"}, nil)); err != nil {
		t.Fatal(err)
	}
	got := s.extensionPlugins("acme")
	if len(got) != 2 || got[0].ID != "extension.first" || got[0].Title != "Title first" || len(got[0].Actions) != 1 || got[1].ID != "extension.second" || len(got[1].Actions) != 0 {
		t.Fatalf("unexpected projection %+v", got)
	}
	if len(got[0].Commands) != 0 {
		t.Fatalf("console exposed machine commands %v", got[0].Commands)
	}
	action := got[0].Actions[0]
	if action.ID != "demo_read" || action.Event != "called" || string(action.Input) != `{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}` {
		t.Fatalf("unexpected action %+v, input %s", action, action.Input)
	}
	if other := s.extensionPlugins("other"); len(other) != 1 || other[0].ID != "extension.elsewhere" || len(other[0].Actions) != 1 {
		t.Fatalf("wrong org projection %+v", other)
	}
}

func TestMachineExtensionPlugins(t *testing.T) {
	s := newOrg(t, postExt{newFakeExt("chat", "Chat")}).server
	m := sdk.Manifest{Name: "demo", Title: "Demo", APIVersion: sdk.ManifestAPIVersion, Version: "1.0.0",
		Features: []sdk.Feature{sdk.FeatureTools, sdk.FeatureSummary}, Tools: []sdk.ToolSpec{
			{Name: "post_chat", Description: "shadowed"},
			{Name: "demo_send", Description: "Send", Capability: "demo:write", InputSchema: json.RawMessage(`{"type":"object","description":"private"}`)},
			{Name: "hire_read", Description: "Read", Audience: []sdk.ToolAudience{sdk.AudienceHires}},
			{Name: "watch", Description: "Watch", FollowUpRead: "hire_read"},
		}}
	if err := s.store.PutOrgExtension(StoredOrgExtension{Org: "acme", Name: m.Name, URL: "https://example.invalid", Manifest: m, HostTokenHash: hash("demo")}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []caller{
		{org: "acme"}, {machine: "desktop"}, {org: "acme", machine: "desktop", mod: &mods.Grant{Mod: "test"}},
		{org: "acme", machine: "desktop", host: "hosted"}, {org: "acme", machine: hireapi.Machine("ops")},
	} {
		if got := s.machineExtensionPlugins(c); len(got) != 0 {
			t.Fatalf("unexpected machine catalog for %+v: %+v", c, got)
		}
	}
	got := s.machineExtensionPlugins(caller{org: "acme", machine: "desktop"})
	if len(got) != 2 || got[0].ID != "extension.chat" || len(got[0].Actions) != 2 || got[1].ID != "extension.demo" || len(got[1].Actions) != 1 {
		t.Fatalf("unexpected machine catalog %+v", got)
	}
	if a := got[1].Actions[0]; a.ID != "demo_send" || string(a.Input) != `{"type":"object"}` {
		t.Fatalf("unexpected action %+v", a)
	}
	if other := s.machineExtensionPlugins(caller{org: "other", machine: "desktop"}); len(other) != 1 || other[0].ID != "extension.chat" {
		t.Fatalf("wrong org catalog %+v", other)
	}
}
