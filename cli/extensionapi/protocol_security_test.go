package extensionapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A call to an extension carries the org's Host API token, so the server never follows where an
// extension's URL redirects it: not on a call, and not when it first reads the manifest.
func TestRemoteCallsNeverFollowARedirect(t *testing.T) {
	var elsewhere atomic.Int32
	var leaked atomic.Value
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		leaked.Store(r.Header.Get(HeaderHostToken))
		WriteJSON(w, http.StatusOK, Manifest{Name: "demo", APIVersion: ManifestAPIVersion, Version: "1.0.0"})
	}))
	defer inside.Close()
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inside.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer ext.Close()

	if _, err := FetchManifest(context.Background(), nil, ext.URL, "s"); err == nil {
		t.Fatal("a manifest was read from where the extension's URL redirected")
	}
	b := NewRemoteBinding(RemoteConfig{
		URL: ext.URL, Secret: "s",
		Manifest:      Manifest{Name: "demo", APIVersion: ManifestAPIVersion, Version: "1.0.0", Features: []Feature{FeatureSend}, Targets: []TargetSpec{{Prefix: "demo:"}}},
		MintHostToken: func(string) (string, error) { return "cde_the-orgs-token", nil },
	})
	if _, perr := b.Send(context.Background(), Caller{Org: "acme"}, "demo:x", "hi", "laptop/cc-1", ""); perr == nil {
		t.Fatal("a send that was redirected came back as sent")
	}
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("%d requests followed the redirect, carrying the host token %q", n, leaked.Load())
	}
}

// A webhook comes in on the server's own origin. What says who the caller is to the server stays
// there, and of the extension's answer only what a webhook's caller needs goes back: never a cookie.
func TestWebhookProxyKeepsTheServersCredentialsAndOrigin(t *testing.T) {
	var got RemoteWebhookRequest
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &got)
		WriteJSON(w, http.StatusOK, RemoteWebhookResponse{
			Status: http.StatusOK,
			Headers: map[string][]string{
				"Content-Type":                {"text/html"},
				"Set-Cookie":                  {"cd_web=stolen; Path=/"},
				"Access-Control-Allow-Origin": {"*"},
			},
			BodyBase64: "PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==",
		})
	}))
	defer ext.Close()
	b := NewRemoteBinding(RemoteConfig{URL: ext.URL, Secret: "s", Manifest: Manifest{
		Name: "demo", APIVersion: ManifestAPIVersion, Version: "1.0.0", Features: []Feature{FeatureWebhooks}, Webhooks: []WebhookSpec{{Path: "/events", Public: true}},
	}})

	r := httptest.NewRequest(http.MethodPost, "/v1/ext/demo/webhook/events", strings.NewReader(`{}`))
	r.Header.Set("Cookie", "cd_web=the-owners-session")
	r.Header.Set("Authorization", "Bearer cd_machine")
	r.Header.Set(HeaderHostToken, "cde_another")
	r.Header.Set("X-Provider-Signature", "v0=abc")
	w := httptest.NewRecorder()
	if !b.ForwardWebhook(w, r, "acme", "/events") {
		t.Fatal("the webhook was not forwarded")
	}

	for _, h := range []string{"Cookie", "Authorization", HeaderHostToken} {
		for k := range got.Headers {
			if http.CanonicalHeaderKey(k) == http.CanonicalHeaderKey(h) {
				t.Errorf("the extension was sent the caller's %s", h)
			}
		}
	}
	if len(got.Headers["X-Provider-Signature"]) != 1 {
		t.Errorf("the provider's signature did not reach the extension: %v", got.Headers)
	}
	res := w.Result()
	if c := res.Header.Get("Set-Cookie"); c != "" {
		t.Errorf("the extension set a cookie on the server's origin: %q", c)
	}
	if h := res.Header.Get("Access-Control-Allow-Origin"); h != "" {
		t.Errorf("the extension opened the server's origin to others: %q", h)
	}
	if res.Header.Get("Content-Type") != "text/html" {
		t.Errorf("content type = %q", res.Header.Get("Content-Type"))
	}
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Errorf("the extension's page can run on the server's origin: CSP %q", csp)
	}
}

func TestCoreNamesAreNotExtensionNames(t *testing.T) {
	for _, name := range []string{"mod", "machine", "agents", "extension"} {
		if !CoreName(name) {
			t.Errorf("%q can be an extension's name, and its approvals would be the server's own", name)
		}
	}
	if CoreName("pagerduty") {
		t.Error("pagerduty is refused")
	}
}
