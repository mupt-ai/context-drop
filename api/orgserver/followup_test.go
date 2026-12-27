package orgserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensionapi/remote"
	"contextdrop.dev/context-drop/internal/hires"
)

type followExt struct{ *fakeExt }

func (e *followExt) Manifest() extensionapi.Manifest {
	m := e.fakeExt.Manifest()
	m.APIVersion = extensionapi.ManifestAPIVersion
	m.Needs = []extensionapi.Need{extensionapi.NeedFollowUp}
	m.Features = []extensionapi.Feature{extensionapi.FeatureTools}
	audience := []extensionapi.ToolAudience{extensionapi.AudienceHires}
	m.Tools = []extensionapi.ToolSpec{{Name: "demo_watch", Description: "Watch", Audience: audience, RequiresRepos: true, FollowUpRead: "demo_read"}, {Name: "demo_read", Description: "Read", Audience: audience, RequiresRepos: true, Safe: true}}
	return m
}
func (e *followExt) CallTool(_ context.Context, c extensionapi.Caller, _ string, _ json.RawMessage) (string, error) {
	return c.FollowUpRef, nil
}

func TestFollowUp(t *testing.T) {
	for _, mode := range []string{"compiled", "remote", "installed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store := testStore(t)
			extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				var in extensionapi.RemoteCallRequest
				if !extensionapi.VerifyRequest("secret", r.Method, r.URL.Path, body, r.Header.Get(extensionapi.HeaderTimestamp), r.Header.Get(extensionapi.HeaderSignature), time.Now()) || json.Unmarshal(body, &in) != nil {
					t.Error("unsigned call")
					w.WriteHeader(403)
					return
				}
				extensionapi.WriteJSON(w, 200, in.Caller.ToCaller().FollowUpRef)
			}))
			defer extSrv.Close()
			start := func() (*org, extensionapi.FollowUps) {
				e := &followExt{newFakeExt("demo", "Demo")}
				agents := newAgents(t, t.TempDir())
				if mode == "compiled" {
					o := newOrgOn(t, store, agents, e)
					return o, e.host.(extensionapi.FollowUps)
				}
				o := newOrgOn(t, store, agents)
				m := e.Manifest()
				if mode == "installed" {
					const token = "cdet_test"
					if _, ok := o.server.registry().Get("acme", m.Name); !ok {
						secret, err := store.Seal("secret")
						if err != nil {
							t.Fatal(err)
						}
						if err := store.PutOrgExtension(StoredOrgExtension{Org: "acme", Name: m.Name, URL: extSrv.URL, Manifest: m, SecretSealed: secret, HostTokenHash: hash(token), Needs: m.Needs}); err != nil {
							t.Fatal(err)
						}
					}
					return o, remote.NewHostClient(o.srv.URL, token, nil)
				}
				if err := o.server.RegisterRemoteExtension(extSrv.URL, "secret", m, m.Needs); err != nil {
					t.Fatal(err)
				}
				return o, remote.NewHostClient(o.srv.URL, hostGrant(t, o, "acme", "demo", extensionapi.NeedFollowUp), nil)
			}
			o, h := start()
			c := o.join(&fakeMachine{name: "laptop"})
			id := staff(t, c)
			if err := c.Post(ctx, "agents/edit", hires.Settings{Name: "ops", Allow: []string{"demo_watch", "demo_read"}}, nil); err != nil {
				t.Fatal(err)
			}
			grants := func(repos, denied []string) {
				t.Helper()
				var st struct {
					Agents map[string]map[string]any `json:"agents"`
				}
				if err := store.UpdateExtension(ctx, hires.Name, "acme", &st, func() error {
					st.Agents["ops"]["repos"] = repos
					st.Agents["ops"]["denied"] = denied
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			grants([]string{"item/1"}, nil)
			fingerprint := func() string {
				var st struct {
					Agents map[string]struct{ Host string }
				}
				_, _ = store.GetExtension(hires.Name, "acme", &st)
				return st.Agents["ops"].Host
			}
			waitFor(t, "worker", func() bool { return fingerprint() != "" })
			caller := extensionapi.Caller{Org: "acme", Machine: "agent-ops", ReplyTo: id, OriginHost: fingerprint()}
			bind := func() (string, error) {
				return o.server.callExtensionTool(ctx, "acme", caller, "demo_watch", json.RawMessage(`{"repo":"item/1"}`))
			}
			ref, err := bind()
			if err != nil || ref == "" {
				t.Fatalf("bind: %q %v", ref, err)
			}
			req := extensionapi.FollowUpRequest{Org: "acme", Action: "demo_read", Resource: "item/1", Ref: ref}
			if err := h.FollowUp(ctx, req); err != nil {
				t.Fatal(err)
			}
			for _, change := range []func(*extensionapi.FollowUpRequest){func(r *extensionapi.FollowUpRequest) { r.Org = "other" }, func(r *extensionapi.FollowUpRequest) { r.Action = "demo_watch" }, func(r *extensionapi.FollowUpRequest) { r.Resource = "item/2" }, func(r *extensionapi.FollowUpRequest) { r.Ref += "!" }} {
				bad := req
				change(&bad)
				if h.FollowUp(ctx, bad) == nil {
					t.Fatal("accepted altered scope")
				}
			}
			if (host{s: o.server, ext: "other"}).FollowUp(ctx, req) == nil {
				t.Fatal("cross-extension use")
			}
			if mode == "remote" && remote.NewHostClient(o.srv.URL, hostGrant(t, o, "acme", "demo"), nil).FollowUp(ctx, req) == nil {
				t.Fatal("missing need accepted")
			}
			o.stop()
			o, h = start()
			c.Server = o.srv.URL
			waitFor(t, "rotation", func() bool { return fingerprint() != "" && fingerprint() != caller.OriginHost })
			if _, err := bind(); err == nil {
				t.Fatal("stale worker bound reference")
			}
			if mode == "installed" {
				o.server.registry().Unregister("acme", "demo")
			} // cold replica
			req.Text = "follow-up received"
			if err := h.FollowUp(ctx, req); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "delivery", func() bool { return fixtureHandledOnce(t, o, "acme", id, req.Text) })
			grants([]string{"item/2"}, nil)
			if h.FollowUp(ctx, req) == nil {
				t.Fatal("revoked repository accepted")
			}
			for _, tool := range []string{"demo_watch", "demo_read"} {
				grants([]string{"*"}, []string{tool})
				if h.FollowUp(ctx, req) == nil {
					t.Fatal("revoked tool accepted", tool)
				}
			}
			grants([]string{"*"}, nil)
			if err := c.Post(ctx, "agents/remove", map[string]string{"name": "ops"}, nil); err != nil {
				t.Fatal(err)
			}
			newID := staff(t, c)
			grants([]string{"*"}, nil)
			if newID == id || h.FollowUp(ctx, req) == nil {
				t.Fatal("replacement accepted")
			}
		})
	}
}
