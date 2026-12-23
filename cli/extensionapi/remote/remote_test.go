package remote_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/extensionapi/remote"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestGoSDKExtensionEndToEndWithOrgServer(t *testing.T) {
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetSealKey("sdk-test-key")
	joinTok, err := store.CreateOrg("acme")
	if err != nil {
		t.Fatal(err)
	}
	srv := orgserver.New(store, "", nil)
	mux := http.NewServeMux()
	srv.Register(mux)
	coreHTTP := httptest.NewServer(mux)
	t.Cleanup(coreHTTP.Close)
	srv.Loopback = coreHTTP.URL

	_, cred, _, err := store.Join(joinTok, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	client := pool.Client{Membership: pool.Membership{Server: coreHTTP.URL, Org: "acme", Machine: "laptop", Credential: cred}}

	const secret = "sdk-shared-secret"
	manifest := extensionapi.Manifest{
		Name:       "notify",
		APIVersion: extensionapi.ManifestAPIVersion,
		Version:    "1.0.0",
		Title:      "Notify",
		Targets:    []extensionapi.TargetSpec{{Prefix: "notify:", Example: "notify:ops"}},
		Features: []extensionapi.Feature{
			extensionapi.FeatureSend,
			extensionapi.FeatureTools,
			extensionapi.FeatureCapabilities,
			extensionapi.FeatureSummary,
			extensionapi.FeatureWebhooks,
			extensionapi.FeatureCommands,
		},
		Capabilities: []extensionapi.CapabilitySpec{{Name: "notify", Methods: []string{"ping"}}},
		Tools:        []extensionapi.ToolSpec{{Name: "notify_ping", Description: "Ping notify", Method: "ping"}},
		Commands:     []extensionapi.CommandSpec{{Name: "check", Short: "Check notify"}},
		Webhooks:     []extensionapi.WebhookSpec{{Path: "/hook", Public: true}},
		Needs:        []extensionapi.Need{extensionapi.NeedState, extensionapi.NeedEntries},
	}

	extSrv, err := remote.New(manifest, remote.WithSecret(secret))
	if err != nil {
		t.Fatal(err)
	}
	extSrv.OnSummary(func(ctx *remote.Context, org string) (extensionapi.Summary, error) {
		return extensionapi.Summary{Title: "Notify", Connected: true, Detail: "ready"}, nil
	}).OnSend(func(ctx *remote.Context, req extensionapi.RemoteSendRequest) (pool.SendResult, *pool.Error) {
		// Exercise Host API state & entries directly from inside the SDK handler!
		if err := ctx.Host.PutState(ctx, req.Org, map[string]string{"last": req.Text}); err != nil {
			return pool.SendResult{}, pool.Errorf("failed", "%v", err)
		}
		if err := ctx.Host.AppendEntry(ctx, req.Org, "sent", extensionapi.Entry{Seq: 1, ID: "m1", Data: req.Target}); err != nil {
			return pool.SendResult{}, pool.Errorf("failed", "%v", err)
		}
		return pool.SendResult{ID: req.Target, Via: "notify"}, nil
	}).OnCall("ping", func(ctx *remote.Context, c extensionapi.Caller, _ json.RawMessage) (any, error) {
		var st map[string]string
		found, err := ctx.Host.GetState(ctx, c.Org, &st)
		if err != nil {
			return nil, err
		}
		entries, err := ctx.Host.ListEntries(ctx, c.Org, "sent", 0)
		if err != nil {
			return nil, err
		}
		return map[string]any{"found": found, "last": st["last"], "entries": len(entries)}, nil
	}).OnCommand("check", func(ctx *remote.Context, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
		return extensionapi.CommandResponse{
			Done:  true,
			Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepText, Text: "notify ok for " + req.Org}},
		}, nil
	}).OnWebhook("/hook", func(ctx *remote.Context, req extensionapi.RemoteWebhookRequest) (extensionapi.RemoteWebhookResponse, error) {
		return extensionapi.RemoteWebhookResponse{
			Status:     http.StatusOK,
			BodyBase64: base64.StdEncoding.EncodeToString([]byte("hook-ok")),
		}, nil
	})

	extHTTP := httptest.NewServer(extSrv)
	t.Cleanup(extHTTP.Close)

	// Register the SDK extension on the org server.
	if err := client.Post(context.Background(), "extensions/add", map[string]string{"url": extHTTP.URL, "secret": secret}, nil); err != nil {
		t.Fatalf("extensions/add: %v", err)
	}

	// Send triggers SDK OnSend -> writes state & entry via HostClient!
	res, err := client.Send(context.Background(), pool.SendRequest{To: "notify:ops", Text: "deploy done"})
	if err != nil || len(res.Results) != 1 || res.Results[0].Via != "notify" {
		t.Fatalf("Send = %+v, %v", res, err)
	}

	// Tool call triggers SDK OnCall("ping") -> reads back state & entry via HostClient!
	var toolOut struct {
		Text string `json:"text"`
	}
	if err := client.Post(context.Background(), "extensions/tools/notify_ping/call", map[string]any{"args": map[string]any{}}, &toolOut); err != nil {
		t.Fatalf("tool call: %v", err)
	}
	if !strings.Contains(toolOut.Text, "deploy done") || !strings.Contains(toolOut.Text, `"entries": 1`) {
		t.Fatalf("unexpected tool output: %s", toolOut.Text)
	}

	// Declarative command works.
	var cmdOut extensionapi.CommandResponse
	if err := client.Post(context.Background(), "extensions/notify/command", map[string]any{"command": []string{"check"}}, &cmdOut); err != nil {
		t.Fatalf("command: %v", err)
	}
	if len(cmdOut.Steps) != 1 || cmdOut.Steps[0].Text != "notify ok for acme" {
		t.Fatalf("cmdOut = %+v", cmdOut)
	}

	// Public webhook works via Funnel PublicHandler.
	pub := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(pub.Close)
	resp, err := http.Post(pub.URL+"/ext/webhooks/org/acme/notify/hook", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("webhook status = %d, want 200", resp.StatusCode)
	}
}

func TestSDKServerRejectsEmptySecretOnSignedRoutes(t *testing.T) {
	manifest := extensionapi.Manifest{
		Name:       "notify",
		APIVersion: extensionapi.ManifestAPIVersion,
		Version:    "1.0.0",
		Title:      "Notify",
		Features:   []extensionapi.Feature{extensionapi.FeatureSummary},
	}
	extSrv, err := remote.New(manifest)
	if err != nil {
		t.Fatal(err)
	}

	// Public /manifest remains readable for discovery before secret exchange.
	rec := httptest.NewRecorder()
	extSrv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/manifest", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /manifest = %d, want 200", rec.Code)
	}

	// All action routes must fail closed with 401 when no signing secret is configured.
	for _, path := range []string{"/send", "/summary", "/disconnect", "/command/check"} {
		rec := httptest.NewRecorder()
		extSrv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"org":"acme"}`)))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("POST %s without secret = %d, want 401", path, rec.Code)
		}
	}
}
