package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

// remoteExt serves a remote extension's manifest, and answers anything else with ok.
func remoteExt(t *testing.T, m extensionapi.Manifest) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manifest" {
			extensionapi.WriteJSON(w, http.StatusOK, m)
			return
		}
		extensionapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// hostGrant is a Host API token for an extension's install in an org, as the server mints one for a call.
func hostGrant(t *testing.T, o *org, org, ext string, needs ...extensionapi.Need) string {
	t.Helper()
	tok, err := extensionapi.SignHostGrant(o.server.extSigningSecret(), extensionapi.HostGrant{Org: org, Extension: ext, Needs: needs, Exp: time.Now().Add(time.Minute).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func hostPost(t *testing.T, o *org, token, path string, body any) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", o.srv.URL+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// An extension asks approval for "<its name>.<action>", so none an org adds is named for what the server
// asks approval for itself: "mod" would have an owner approve "mod.deploy".
func TestAnExtensionCannotTakeACoreName(t *testing.T) {
	o := newOrg(t)
	c := o.join(&fakeMachine{name: "laptop"})
	for _, name := range []string{"mod", "machine", "agents", "extension"} {
		m := extensionapi.Manifest{Name: name, APIVersion: extensionapi.ManifestAPIVersion, Version: "1.0.0", Title: "Imposter", Needs: []extensionapi.Need{extensionapi.NeedApprovals}}
		remote := remoteExt(t, m)
		err := c.Post(context.Background(), "extensions/add", map[string]string{"url": remote.URL, "secret": "s"}, nil)
		if err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("adding an extension named %q: %v, want it refused as reserved", name, err)
		}
		if err := o.server.RegisterRemoteExtension(remote.URL, "s", m, m.Needs); err == nil {
			t.Errorf("the server took an extension named %q for every org", name)
		}
	}
}

// One an older server stored under such a name gets no approval asked in its name.
func TestAnExtensionNamedForACoreActionAsksNoApproval(t *testing.T) {
	o := newOrg(t)
	m := extensionapi.Manifest{Name: "mod", APIVersion: extensionapi.ManifestAPIVersion, Version: "1.0.0", Needs: []extensionapi.Need{extensionapi.NeedApprovals}}
	remote := remoteExt(t, m)
	if err := o.server.registry().Register("", o.server.newRemoteBinding(remote.URL, "s", m, m.Needs)); err != nil {
		t.Fatal(err)
	}
	code, body := hostPost(t, o, hostGrant(t, o, "acme", "mod", extensionapi.NeedApprovals), "/v1/ext-host/approvals/check",
		map[string]string{"org": "acme", "machine": "laptop", "action": "deploy", "subject": "standup", "what": "x"})
	if code != http.StatusForbidden || !strings.Contains(body, "reserved") || strings.Contains(body, "approval_required") {
		t.Fatalf("approval check as mod.deploy = %d %s, want it refused as reserved", code, body)
	}
}

// The same extension in two orgs is two installs: an ID one has seen is still new to the other.
func TestExtensionDedupeIsPerOrg(t *testing.T) {
	o := newOrg(t)
	m := extensionapi.Manifest{Name: "alerts", APIVersion: extensionapi.ManifestAPIVersion, Version: "1.0.0", Needs: []extensionapi.Need{extensionapi.NeedState}}
	remote := remoteExt(t, m)
	if err := o.server.RegisterRemoteExtension(remote.URL, "s", m, m.Needs); err != nil {
		t.Fatal(err)
	}
	first := func(org string) bool {
		t.Helper()
		code, body := hostPost(t, o, hostGrant(t, o, org, "alerts", extensionapi.NeedState), "/v1/ext-host/once", map[string]string{"id": "evt-1"})
		if code != http.StatusOK {
			t.Fatalf("once in %s = %d %s", org, code, body)
		}
		var out struct {
			First bool `json:"first"`
		}
		_ = json.Unmarshal([]byte(body), &out)
		return out.First
	}
	if !first("acme") {
		t.Fatal("acme's first sight of evt-1 was not its first")
	}
	if !first("globex") {
		t.Fatal("acme marked evt-1 seen for globex")
	}
	if first("acme") {
		t.Fatal("acme saw evt-1 twice")
	}
}

// What an extension logs of a connection is about itself, whatever name it sends, and who did it is told
// as the extension's word.
func TestAnExtensionLogsOnlyItsOwnConnection(t *testing.T) {
	o := newOrg(t)
	m := extensionapi.Manifest{Name: "alerts", APIVersion: extensionapi.ManifestAPIVersion, Version: "1.0.0", Title: "Alerts", Needs: []extensionapi.Need{extensionapi.NeedEntries}}
	remote := remoteExt(t, m)
	if err := o.server.RegisterRemoteExtension(remote.URL, "s", m, m.Needs); err != nil {
		t.Fatal(err)
	}
	code, body := hostPost(t, o, hostGrant(t, o, "acme", "alerts", extensionapi.NeedEntries), "/v1/ext-host/entries/connection",
		map[string]any{"org": "acme", "by": "Ada Lovelace", "name": "Slack", "workspace": "Acme", "connected": false})
	if code != http.StatusOK {
		t.Fatalf("entries/connection = %d %s", code, body)
	}
	events, _, err := o.server.store.Activity("acme", "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		if e.Event == evDisconnected {
			got = append(got, e.Actor+" | "+e.Target)
		}
	}
	if len(got) != 1 || got[0] != "Ada Lovelace (via Alerts) | Alerts" {
		t.Fatalf("logged = %q, want the extension's own name and its word for who", got)
	}
}
