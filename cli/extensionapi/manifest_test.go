package extensionapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

type stubExt struct {
	name string
}

func (s *stubExt) Name() string                        { return s.name }
func (s *stubExt) Owns(target string) bool             { return target == s.name+":1" }
func (s *stubExt) Register(*http.ServeMux, Host) error { return nil }
func (s *stubExt) Send(context.Context, Caller, string, string, string, string) (SendResult, *Error) {
	return SendResult{ID: s.name + ":1", Via: s.name}, nil
}
func (s *stubExt) Capabilities() []string { return []string{s.name} }
func (s *stubExt) Public(*http.ServeMux)  {}
func (s *stubExt) Summary(context.Context, string) Summary {
	return Summary{Title: "Stub", Connected: true}
}
func (s *stubExt) Disconnect(context.Context, string) (bool, error) { return true, nil }
func (s *stubExt) ConnectURL(string, string) (string, bool)         { return "https://example.com/oauth", true }
func (s *stubExt) FinishConnect(*http.Request, string, string, string) error {
	return nil
}
func (s *stubExt) SetupForm(context.Context, string, string, map[string]string) error { return nil }
func (s *stubExt) SetIcon(context.Context, string, string, []byte) error              { return nil }
func (s *stubExt) SetAgentIcon(context.Context, string, string, string, []byte) error { return nil }
func (s *stubExt) Run(context.Context)                                                {}
func (s *stubExt) Attachment(context.Context, string, string, Attachment) (File, error) {
	return File{}, nil
}
func (s *stubExt) Receipts(context.Context, string, []Receipt) {}
func (s *stubExt) HandleMethod(w http.ResponseWriter, r *http.Request, c Caller, method string) bool {
	if method != "ping" {
		return false
	}
	WriteJSON(w, http.StatusOK, map[string]string{"pong": c.Org})
	return true
}

func TestManifestValidationAndFeaturesMapping(t *testing.T) {
	ext := &stubExt{name: "pagerduty"}
	m := ManifestOf(ext)
	if err := m.Validate(); err != nil {
		t.Fatalf("ManifestOf(stubExt) invalid: %v", err)
	}
	for _, want := range []Feature{
		FeatureCapabilities, FeatureWebhooks, FeatureSummary, FeatureDisconnect,
		FeatureConnect, FeatureForm, FeatureIcons, FeatureAgentIcons,
		FeatureBackground, FeatureAttachments, FeatureWatch,
	} {
		if !m.HasFeature(want) {
			t.Errorf("expected feature %q in %v", want, m.Features)
		}
	}

	// Validation error cases.
	bad := []Manifest{
		{Name: "BadName", APIVersion: ManifestAPIVersion, Version: "1.0.0"},
		{Name: "ok", APIVersion: "v99", Version: "1.0.0"},
		{Name: "ok", APIVersion: ManifestAPIVersion, Version: "not-semver"},
		{Name: "ok", APIVersion: ManifestAPIVersion, Version: "1.0.0", Features: []Feature{"nope"}},
		{Name: "ok", APIVersion: ManifestAPIVersion, Version: "1.0.0", Needs: []Need{"root"}},
		{Name: "ok", APIVersion: ManifestAPIVersion, Version: "1.0.0", Targets: []TargetSpec{{Regex: "["}}},
		{Name: "ok", APIVersion: ManifestAPIVersion, Version: "1.0.0", Tools: []ToolSpec{{Name: "a", Description: "d"}, {Name: "a", Description: "d"}}},
		{Name: "ok", APIVersion: ManifestAPIVersion, Version: "1.0.0", Webhooks: []WebhookSpec{{Path: "no-slash"}}},
		{Name: "ok", APIVersion: ManifestAPIVersion, Version: "1.0.0", Connect: &ConnectDescriptor{Kind: "magic"}},
	}
	for i, bm := range bad {
		if err := bm.Validate(); err == nil {
			t.Errorf("case %d: expected validation error for %+v", i, bm)
		}
	}
}

// A manifest written while hires were called persistent agents names its tools' audience "persistent". An
// org's server keeps such a manifest, so it is read as naming hires, and passes the checks a new one does.
func TestAManifestFromBeforeHiresStillGivesThemItsTools(t *testing.T) {
	var m Manifest
	old := `{"name":"acme","api_version":"` + ManifestAPIVersion + `","version":"1.0.0","tools":[{"name":"acme_ping","description":"Ping","audience":["persistent"]}]}`
	if err := json.Unmarshal([]byte(old), &m); err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("an older manifest is refused: %v", err)
	}
	if !m.Tools[0].HasAudience(AudienceHires) || m.Tools[0].HasAudience(AudienceAgents) {
		t.Fatalf("audience = %v, want hires alone", m.Tools[0].Audience)
	}
}

func TestSemverRangeMatching(t *testing.T) {
	cases := []struct {
		version string
		rng     string
		want    bool
	}{
		{"1.2.3", "*", true},
		{"1.2.3", "", true},
		{"1.2.3", "1.2.3", true},
		{"1.2.3", "=1.2.3", true},
		{"1.2.4", "1.2.3", false},
		{"1.5.0", "^1.2.3", true},
		{"2.0.0", "^1.2.3", false},
		{"0.2.5", "^0.2.3", true},
		{"0.3.0", "^0.2.3", false},
		{"0.0.3", "^0.0.3", true},
		{"0.0.4", "^0.0.3", false},
		{"1.2.9", "~1.2.3", true},
		{"1.3.0", "~1.2.3", false},
		{"1.5.0", ">=1.0.0 <2.0.0", true},
		{"2.0.0", ">=1.0.0 <2.0.0", false},
		{"2.1.0", "^1.0.0 || ^2.0.0", true},
		{"1.9.0", "1.x", true},
		{"2.0.0", "1.x", false},
	}
	for _, tc := range cases {
		got, err := MatchSemverRange(tc.version, tc.rng)
		if err != nil {
			t.Fatalf("MatchSemverRange(%q, %q): %v", tc.version, tc.rng, err)
		}
		if got != tc.want {
			t.Errorf("MatchSemverRange(%q, %q) = %v, want %v", tc.version, tc.rng, got, tc.want)
		}
	}
	if _, err := MatchSemverRange("1.0.0", "bogus"); err == nil {
		t.Fatal("expected error for bogus range")
	}
}

func TestRegistryUnifiesLocalAndRemote(t *testing.T) {
	reg := NewRegistry()
	local := NewLocalBinding(&stubExt{name: "stub"}, &Manifest{
		Name:       "stub",
		APIVersion: ManifestAPIVersion,
		Version:    "1.0.0",
		Targets:    []TargetSpec{{Prefix: "stub:"}},
		Capabilities: []CapabilitySpec{
			{Name: "stub", Methods: []string{"ping"}},
		},
		Tools: []ToolSpec{
			{Name: "stub_ping", Description: "Ping stub", Method: "ping", Audience: []ToolAudience{AudienceAgents, AudienceHires}, Safe: true},
		},
		Webhooks: []WebhookSpec{
			{Path: "/v1/stub/events", Public: true},
		},
		ModTypes: "export type StubPong = { pong: string }",
	})
	if err := reg.Register("", local); err != nil {
		t.Fatal(err)
	}

	// Org-scoped extension cannot shadow a server-wide extension.
	if err := reg.Register("acme", local); err == nil {
		t.Fatal("expected shadow conflict error")
	}

	// Register a remote extension for org acme.
	remoteManifest := Manifest{
		Name:       "pagerduty",
		APIVersion: ManifestAPIVersion,
		Version:    "2.1.0",
		Targets:    []TargetSpec{{Prefix: "pd:"}},
		Features:   []Feature{FeatureSend, FeatureTools, FeatureCapabilities, FeatureSummary, FeatureWebhooks},
		Capabilities: []CapabilitySpec{
			{Name: "pagerduty", Methods: []string{"incidents"}},
		},
		Tools: []ToolSpec{
			{Name: "pd_incidents", Description: "List incidents", Method: "incidents", Audience: []ToolAudience{AudienceAgents}},
		},
		Webhooks: []WebhookSpec{
			{Path: "/events", Public: true},
			{Path: "/internal", Public: false},
		},
		Needs:    []Need{NeedDeliver, NeedAgentName},
		ModTypes: "export type Incident = { id: string }",
	}
	remote := NewRemoteBinding(RemoteConfig{URL: "http://127.0.0.1:9999", Manifest: remoteManifest})
	if err := reg.Register("acme", remote); err != nil {
		t.Fatal(err)
	}

	// Org acme sees both; org beta sees only global stub.
	if got := len(reg.All("acme")); got != 2 {
		t.Fatalf("acme All = %d, want 2", got)
	}
	if got := len(reg.All("beta")); got != 1 {
		t.Fatalf("beta All = %d, want 1", got)
	}
	if b, ok := reg.Owns("acme", "pd:INC-1"); !ok || b.Manifest().Name != "pagerduty" {
		t.Fatalf("Owns(pd:INC-1) = %v, %v", b, ok)
	}
	if _, ok := reg.Owns("beta", "pd:INC-1"); ok {
		t.Fatal("beta should not see acme's remote extension")
	}
	if caps := reg.CapabilityNames("acme"); !slices.Equal(caps, []string{"stub", "pagerduty"}) {
		t.Fatalf("acme capabilities = %v", caps)
	}
	if tools := reg.Tools("acme", AudienceHires); len(tools) != 1 || tools[0].Tool.Name != "stub_ping" {
		t.Fatalf("hire tools = %+v", tools)
	}
	if whs := reg.PublicWebhooks(); len(whs) != 2 {
		t.Fatalf("public webhooks = %+v, want 2 (private excluded)", whs)
	}
	if types := reg.ModTypes("acme"); types["stub"] == "" || types["pagerduty"] == "" {
		t.Fatalf("ModTypes = %+v", types)
	}

	// LocalBinding CallTool executes through MethodHandler.
	out, err := local.CallTool(context.Background(), NewCaller("acme", "laptop", "", nil), "stub_ping", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("local CallTool: %v", err)
	}
	if out == "" {
		t.Fatal("expected non-empty output")
	}
}

func TestRequestSigningAndHostGrantTokens(t *testing.T) {
	now := time.Unix(1700000000, 0)
	secret := "super-secret"
	body := []byte(`{"org":"acme"}`)
	sig := SignRequest(secret, "POST", "/send", body, now.Unix())

	if !VerifyRequest(secret, "POST", "/send", body, "1700000000", sig, now.Add(time.Minute)) {
		t.Fatal("valid signature rejected")
	}
	if VerifyRequest(secret, "POST", "/send", []byte(`{"org":"evil"}`), "1700000000", sig, now) {
		t.Fatal("tampered body accepted")
	}
	if VerifyRequest(secret, "POST", "/send", body, "1700000000", sig, now.Add(10*time.Minute)) {
		t.Fatal("expired timestamp accepted")
	}
	if VerifyRequest("wrong", "POST", "/send", body, "1700000000", sig, now) {
		t.Fatal("wrong secret accepted")
	}

	// Host grant token round-trip.
	grant := HostGrant{Org: "acme", Extension: "pagerduty", Needs: []Need{NeedDeliver, NeedEntries}, Exp: now.Add(5 * time.Minute).Unix()}
	tok, err := SignHostGrant(secret, grant)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := VerifyHostGrant(secret, tok, now)
	if !ok || got.Org != "acme" || got.Extension != "pagerduty" || !got.HasNeed(NeedDeliver) || got.HasNeed(NeedAsk) {
		t.Fatalf("VerifyHostGrant = %+v, %v", got, ok)
	}
	if _, ok := VerifyHostGrant(secret, tok, now.Add(6*time.Minute)); ok {
		t.Fatal("expired host grant accepted")
	}
	if _, ok := VerifyHostGrant("other", tok, now); ok {
		t.Fatal("host grant verified with wrong secret")
	}
}

func TestRemoteBindingHTTPProtocol(t *testing.T) {
	secret := "ext-secret"
	manifest := Manifest{
		Name:       "demo",
		APIVersion: ManifestAPIVersion,
		Version:    "1.2.0",
		Title:      "Demo",
		Targets:    []TargetSpec{{Prefix: "demo:"}},
		Features:   []Feature{FeatureSend, FeatureTools, FeatureCapabilities, FeatureSummary, FeatureDisconnect, FeatureConnect, FeatureForm, FeatureWebhooks, FeatureCommands},
		Tools:      []ToolSpec{{Name: "demo_echo", Description: "Echo", Method: "echo"}},
		Webhooks:   []WebhookSpec{{Path: "/events", Public: true}},
		Needs:      []Need{NeedDeliver},
	}

	var gotHostToken, gotHostURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/manifest" {
			if !VerifyRequest(secret, r.Method, r.URL.Path, body, r.Header.Get(HeaderTimestamp), r.Header.Get(HeaderSignature), time.Now()) {
				WriteError(w, http.StatusUnauthorized, "unauthorized", "bad signature")
				return
			}
			gotHostToken = r.Header.Get(HeaderHostToken)
			gotHostURL = r.Header.Get(HeaderHostURL)
		}
		switch r.URL.Path {
		case "/manifest":
			WriteJSON(w, http.StatusOK, manifest)
		case "/send":
			var in RemoteSendRequest
			_ = json.Unmarshal(body, &in)
			WriteJSON(w, http.StatusOK, SendResult{ID: in.Target, Via: "demo"})
		case "/call/echo":
			var in RemoteCallRequest
			_ = json.Unmarshal(body, &in)
			WriteJSON(w, http.StatusOK, map[string]any{"org": in.Org, "input": in.Input})
		case "/summary":
			WriteJSON(w, http.StatusOK, Summary{Title: "Demo", Connected: true, Detail: "ok"})
		case "/disconnect":
			WriteJSON(w, http.StatusOK, RemoteDisconnectResponse{WasConnected: true})
		case "/connect":
			WriteJSON(w, http.StatusOK, RemoteConnectResponse{URL: "https://demo.example/auth", OK: true})
		case "/connect/finish":
			WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
		case "/command/status":
			WriteJSON(w, http.StatusOK, CommandResponse{Done: true, Steps: []CommandStep{{Kind: StepText, Text: "all green"}}})
		case "/webhook/events":
			var in RemoteWebhookRequest
			_ = json.Unmarshal(body, &in)
			WriteJSON(w, http.StatusOK, RemoteWebhookResponse{
				Status:     http.StatusAccepted,
				Headers:    map[string][]string{"X-Demo": {"yes"}},
				BodyBase64: base64.StdEncoding.EncodeToString([]byte("accepted:" + in.Path)),
			})
		default:
			WriteError(w, http.StatusNotFound, "unknown_method", "nope")
		}
	}))
	defer srv.Close()

	fetched, err := FetchManifest(context.Background(), srv.Client(), srv.URL, secret)
	if err != nil || fetched.Name != "demo" {
		t.Fatalf("FetchManifest = %+v, %v", fetched, err)
	}

	rb := NewRemoteBinding(RemoteConfig{
		URL:           srv.URL,
		Manifest:      fetched,
		Secret:        secret,
		ApprovedNeeds: []Need{NeedDeliver},
		HostURL:       func() string { return "http://core.local" },
		MintHostToken: func(org string) (string, error) { return "cde_tok_" + org, nil },
		Client:        srv.Client(),
	})

	c := NewCaller("acme", "laptop", "", nil)
	res, perr := rb.Send(context.Background(), c, "demo:1", "hello", "bot", "laptop/cc-1")
	if perr != nil || res.Via != "demo" {
		t.Fatalf("Send = %+v, %v", res, perr)
	}
	if gotHostToken != "cde_tok_acme" || gotHostURL != "http://core.local" {
		t.Fatalf("host headers = %q, %q", gotHostToken, gotHostURL)
	}

	out, err := rb.CallTool(context.Background(), c, "demo_echo", json.RawMessage(`{"x":1}`))
	if err != nil || out == "" {
		t.Fatalf("CallTool = %q, %v", out, err)
	}

	sum, ok := rb.Summary(context.Background(), "acme")
	if !ok || !sum.Connected || sum.Name != "demo" {
		t.Fatalf("Summary = %+v, %v", sum, ok)
	}

	if link, ok := rb.ConnectURL(context.Background(), "acme", "st1"); !ok || link != "https://demo.example/auth" {
		t.Fatalf("ConnectURL = %q, %v", link, ok)
	}
	if err := rb.FinishConnect(httptest.NewRequest("GET", "/?code=c1", nil), "acme", "Ada", "c1", "st1"); err != nil {
		t.Fatalf("FinishConnect: %v", err)
	}
	cmdResp, err := rb.RunCommand(context.Background(), CommandRequest{Org: "acme", Caller: c, Command: []string{"status"}})
	if err != nil || len(cmdResp.Steps) != 1 || cmdResp.Steps[0].Text != "all green" {
		t.Fatalf("RunCommand = %+v, %v", cmdResp, err)
	}

	rec := httptest.NewRecorder()
	whReq := httptest.NewRequest("POST", "/v1/ext/demo/webhooks/events", nil)
	if !rb.ForwardWebhook(rec, whReq, "acme", "/events") {
		t.Fatal("ForwardWebhook returned false")
	}
	if rec.Code != http.StatusAccepted || rec.Header().Get("X-Demo") != "yes" || rec.Body.String() != "accepted:/events" {
		t.Fatalf("webhook resp = %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}

	if was, err := rb.Disconnect(context.Background(), "acme"); err != nil || !was {
		t.Fatalf("Disconnect = %v, %v", was, err)
	}
}

func TestRemoteBindingRejectsEmptySecret(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		WriteJSON(w, http.StatusOK, SendResult{Via: "demo"})
	}))
	defer srv.Close()

	rb := NewRemoteBinding(RemoteConfig{
		URL:      srv.URL,
		Manifest: Manifest{APIVersion: ManifestAPIVersion, Name: "demo", Version: "1.0.0"},
		Client:   srv.Client(),
	})
	_, perr := rb.Send(context.Background(), NewCaller("acme", "laptop", "", nil), "demo:1", "hi", "bot", "")
	if perr == nil {
		t.Fatal("RemoteBinding.Send succeeded with empty signing secret")
	}
	if called {
		t.Fatal("RemoteBinding sent an unsigned HTTP request when Secret was empty")
	}
}
