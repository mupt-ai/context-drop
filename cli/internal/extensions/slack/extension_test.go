package slack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
)

// fakeHostAPI serves Context Drop's /v1/ext-host/* endpoints over HTTP for standalone service tests,
// verifying bearer cde_ tokens and recording deliveries/asks/approvals.
type fakeHostAPI struct {
	mu           sync.Mutex
	secret       string
	orgs         map[string]bool
	front        map[string]string
	asApp        map[string]bool
	style        map[string]string
	machinePhoto map[string]string
	agentNames   map[string]string
	needApproval map[string]*ApprovalChallenge
	deliveries   []deliveredMsg
	asks         []string
	reached      []string
	connections  []string
}

type deliveredMsg struct {
	Org     string
	Agent   string
	Text    string
	From    string
	Watched bool
}

func newFakeHostAPI(secret string) *fakeHostAPI {
	return &fakeHostAPI{
		secret:       secret,
		orgs:         map[string]bool{"acme": true, "beta": true},
		front:        map[string]string{},
		asApp:        map[string]bool{},
		style:        map[string]string{},
		machinePhoto: map[string]string{},
		agentNames:   map[string]string{},
		needApproval: map[string]*ApprovalChallenge{},
	}
}

func (f *fakeHostAPI) mintToken(org string, needs []extensions.Need) string {
	tok, err := extensions.SignHostGrant(f.secret, extensions.HostGrant{
		Org:       org,
		Extension: Name,
		Needs:     needs,
		Exp:       time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		panic(err)
	}
	return tok
}

func (f *fakeHostAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	grant, ok := extensions.VerifyHostGrant(f.secret, tok, time.Now())
	if !ok {
		extensions.WriteError(w, http.StatusUnauthorized, "unauthorized", "bad host token")
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	org, _ := body["org"].(string)
	if org == "" {
		org = grant.Org
	}
	if org != grant.Org {
		extensions.WriteError(w, http.StatusForbidden, "forbidden", "wrong org")
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/v1/ext-host/deliver":
		if !grant.HasNeed(extensions.NeedDeliver) {
			extensions.WriteError(w, http.StatusForbidden, "forbidden", "missing deliver need")
			return
		}
		agent, _ := body["agent"].(string)
		text, _ := body["text"].(string)
		from, _ := body["from"].(string)
		_, watched := body["watch"]
		f.deliveries = append(f.deliveries, deliveredMsg{Org: org, Agent: agent, Text: text, From: from, Watched: watched})
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"delivered": true})
	case "/v1/ext-host/ask":
		if !grant.HasNeed(extensions.NeedAsk) {
			extensions.WriteError(w, http.StatusForbidden, "forbidden", "missing ask need")
			return
		}
		q, _ := body["question"].(string)
		f.asks = append(f.asks, q)
		extensions.WriteJSON(w, http.StatusOK, map[string]string{"answer": "42"})
	case "/v1/ext-host/address":
		addr, _ := body["address"].(string)
		if addr == "agent-ops" {
			extensions.WriteJSON(w, http.StatusOK, map[string]string{"id": "agent-ops/pi-1"})
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]string{"id": addr})
	case "/v1/ext-host/agent-name":
		out := map[string]string{}
		if ag, _ := body["agent"].(string); ag != "" {
			name := f.agentNames[ag]
			if name == "" {
				name = ag
			}
			out["name"] = name
		}
		if m, _ := body["machine"].(string); m != "" {
			out["machine_photo"] = f.machinePhoto[m]
		}
		extensions.WriteJSON(w, http.StatusOK, out)
	case "/v1/ext-host/approvals/check":
		action, _ := body["action"].(string)
		if ch := f.needApproval[action]; ch != nil {
			extensions.WriteJSON(w, http.StatusAccepted, map[string]any{"approval": ch})
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"approved": true})
	case "/v1/ext-host/entries/connection":
		ws, _ := body["workspace"].(string)
		f.connections = append(f.connections, org+":"+ws)
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case "/v1/ext-host/routing/front":
		if ag, ok := f.front[org]; ok {
			extensions.WriteJSON(w, http.StatusOK, map[string]any{"agent": ag, "ok": true})
			return
		}
		extensions.WriteJSON(w, http.StatusOK, map[string]any{"ok": false})
	case "/v1/ext-host/routing/as-app":
		ag, _ := body["agent"].(string)
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"as_app": f.asApp[ag]})
	case "/v1/ext-host/routing/reached":
		ag, _ := body["agent"].(string)
		ch, _ := body["channel"].(string)
		f.reached = append(f.reached, org+":"+ag+":"+ch)
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case "/v1/ext-host/routing/listeners":
		extensions.WriteJSON(w, http.StatusOK, map[string]any{"listeners": []any{}})
	case "/v1/ext-host/routing/may-reach":
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"allowed": true})
	case "/v1/ext-host/routing/style":
		extensions.WriteJSON(w, http.StatusOK, map[string]string{"style": f.style[org]})
	case "/v1/ext-host/routing/has-org":
		extensions.WriteJSON(w, http.StatusOK, map[string]bool{"exists": f.orgs[org]})
	default:
		extensions.WriteError(w, http.StatusNotFound, "not_found", "unknown host endpoint "+r.URL.Path)
	}
}

// stubSlackAPI is a minimal Slack Web API stand-in for package-level extension tests.
type stubSlackAPI struct {
	mu       sync.Mutex
	posted   []map[string]any
	auths    []string
	messages []map[string]any
	apps     int
	ts       int
}

func (s *stubSlackAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/")
	args := map[string]any{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		_ = r.ParseForm()
		for k, v := range r.PostForm {
			args[k] = v[0]
		}
	} else if r.Method == http.MethodPost {
		_ = json.NewDecoder(r.Body).Decode(&args)
	}
	for k, v := range r.URL.Query() {
		args[k] = v[0]
	}

	s.mu.Lock()
	s.auths = append(s.auths, method+":"+r.Header.Get("Authorization"))
	s.ts++
	ts := "1700000000.00010" + string(rune('0'+s.ts%10))
	var out map[string]any
	switch method {
	case "chat.postMessage":
		s.posted = append(s.posted, args)
		out = map[string]any{"ok": true, "channel": args["channel"], "ts": ts}
	case "conversations.list":
		out = map[string]any{"ok": true, "channels": []map[string]any{
			{"id": "C0123ABCD", "name": "deploys"},
			{"id": "C0999ZZZZ", "name": "general"},
		}}
	case "conversations.history", "conversations.replies":
		msgs := s.messages
		if msgs == nil {
			msgs = []map[string]any{{"ts": "1700000000.000100", "user": "U0000ALX", "text": "hello from slack"}}
		}
		out = map[string]any{"ok": true, "messages": msgs}
	case "conversations.open":
		out = map[string]any{"ok": true, "channel": map[string]any{"id": "D0123ALX"}}
	case "users.list":
		out = map[string]any{"ok": true, "members": []map[string]any{
			{"id": "U0000ALX", "name": "alex", "profile": map[string]any{"display_name": "Alex"}},
		}}
	case "users.info":
		out = map[string]any{"ok": true, "user": map[string]any{"id": "U0000ALX", "name": "alex", "profile": map[string]any{"display_name": "Alex"}}}
	case "tooling.tokens.rotate":
		out = map[string]any{"ok": true, "token": "xoxe.xoxp-cfg", "refresh_token": "xoxe-next-refresh", "team_id": "T1", "user_id": "U0000ALX", "exp": time.Now().Add(12 * time.Hour).Unix()}
	case "apps.manifest.create":
		s.apps++
		appID := "A000000" + string(rune('0'+s.apps))
		out = map[string]any{"ok": true, "app_id": appID, "credentials": map[string]any{"client_id": "cid-" + appID, "client_secret": "csec-" + appID, "signing_secret": "ssec-" + appID}}
	case "apps.manifest.update", "apps.manifest.delete", "apps.icon.set", "reactions.add", "reactions.remove":
		out = map[string]any{"ok": true}
	case "oauth.v2.access":
		out = map[string]any{"ok": true, "access_token": "xoxb-fresh-tok", "scope": strings.Join(Scopes, ","), "bot_user_id": "U0000BOT", "authed_user": map[string]any{"id": "U0000ALX"}, "team": map[string]any{"id": "T1", "name": "Acme"}}
	case "openid.connect.token":
		out = map[string]any{"ok": true, "access_token": "user-tok"}
	case "openid.connect.userInfo":
		out = map[string]any{"ok": true, "sub": "U0000ALX", "name": "Alex", "https://slack.com/team_id": "T1"}
	default:
		out = map[string]any{"ok": true}
	}
	s.mu.Unlock()
	_ = json.NewEncoder(w).Encode(out)
}

func TestManifestValidatesAndMatchesContract(t *testing.T) {
	m := ExtensionManifest()
	if err := m.Validate(); err != nil {
		t.Fatalf("Manifest.Validate(): %v", err)
	}
	if m.Name != "slack" || m.APIVersion != extensions.ManifestAPIVersion {
		t.Fatalf("unexpected header: name=%q api=%q", m.Name, m.APIVersion)
	}
	for _, target := range []string{"#deploys", "@alex", "slack:C0123ABCD/1700000000.000100"} {
		if !m.MatchesTarget(target) {
			t.Errorf("manifest does not match required target %q", target)
		}
	}
	if m.MatchesTarget("linear:ENG-123") || m.MatchesTarget("laptop/cc-1234") {
		t.Errorf("manifest matched non-Slack target")
	}

	// Verify all required features, tools, public webhooks, commands, and needs.
	for _, f := range []extensions.Feature{
		extensions.FeatureSend, extensions.FeatureTools, extensions.FeatureCapabilities,
		extensions.FeatureConnect, extensions.FeatureWebhooks, extensions.FeatureSource,
		extensions.FeatureOverhear, extensions.FeatureAttachments, extensions.FeatureIcons,
		extensions.FeatureCommands,
	} {
		if !m.HasFeature(f) {
			t.Errorf("manifest missing feature %q", f)
		}
	}
	toolAudiences := map[string]extensions.ToolAudience{}
	for _, ts := range m.Tools {
		if len(ts.Audience) > 0 {
			toolAudiences[ts.Name] = ts.Audience[0]
		}
	}
	if toolAudiences["slack_read"] != extensions.AudienceAgents ||
		toolAudiences["message_slack"] != extensions.AudiencePersistent ||
		toolAudiences["read_slack"] != extensions.AudiencePersistent {
		t.Fatalf("unexpected tools/audiences: %+v", toolAudiences)
	}
	// Slack owns its own DB & token key, so it must NOT request NeedState from core.
	if m.HasNeed(extensions.NeedState) {
		t.Fatalf("slack manifest should not request NeedState")
	}
	for _, need := range []extensions.Need{
		extensions.NeedDeliver, extensions.NeedAsk, extensions.NeedAddress,
		extensions.NeedAgentName, extensions.NeedRouting, extensions.NeedApprovals, extensions.NeedEntries,
	} {
		if !m.HasNeed(need) {
			t.Errorf("manifest missing need %q", need)
		}
	}

	// Verify LocalBinding registers cleanly into MemoryRegistry.
	reg := extensions.NewRegistry()
	if err := reg.Register("", extensions.NewLocalBinding(&Ext{}, nil)); err != nil {
		t.Fatalf("registry.Register(LocalBinding): %v", err)
	}
	if _, ok := reg.FindTool("acme", "slack_read", extensions.AudienceAgents); !ok {
		t.Fatalf("slack_read not discoverable for agents")
	}
	if _, ok := reg.FindTool("acme", "message_slack", extensions.AudiencePersistent); !ok {
		t.Fatalf("message_slack not discoverable for persistent agents")
	}
	pub := reg.PublicWebhooks()
	var pubPaths []string
	for _, w := range pub {
		pubPaths = append(pubPaths, w.Webhook.Path)
	}
	for _, want := range []string{"/v1/slack/events/{org}", "/v1/slack/bots/events/{app}", "/v1/slack/icons/{name}"} {
		if !slices.Contains(pubPaths, want) {
			t.Errorf("public webhooks missing %q: %v", want, pubPaths)
		}
	}
	if slices.Contains(pubPaths, "/v1/slack/oauth") {
		t.Errorf("/v1/slack/oauth must not be public on Funnel")
	}
}

func TestKeyRingUnsealsLegacyAndResealsVerified(t *testing.T) {
	oldRing, err := NewKeyRing("old-core-token-key")
	if err != nil {
		t.Fatal(err)
	}
	newRing, err := NewKeyRing("new-slack-token-key", "old-core-token-key")
	if err != nil {
		t.Fatal(err)
	}
	pureNewRing, err := NewKeyRing("new-slack-token-key")
	if err != nil {
		t.Fatal(err)
	}

	sealOld := func(s string) string {
		c, err := oldRing.Seal(s)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	st := state{
		App: &OrgApp{
			AppID:               "A1",
			Name:                "Acme",
			ClientID:            "cid-1",
			ClientSecretSealed:  sealOld("app-client-secret"),
			SigningSecretSealed: sealOld("app-signing-secret"),
		},
		Installs: []Workspace{{
			Org:           "acme",
			TeamID:        "T1",
			TeamName:      "Acme",
			BotUserID:     "U0BOT",
			AppID:         "A1",
			TokenSealed:   sealOld("xoxb-workspace-token"),
			SigningSealed: sealOld("app-signing-secret"),
		}},
		BotConfig: &BotConfig{
			TokenSealed:   sealOld("xoxe.xoxp-cfg"),
			RefreshSealed: sealOld("xoxe-refresh"),
		},
		Bots: []Bot{{
			AppID:               "ABOT1",
			Name:                "ops",
			Agent:               "agent-ops/pi-1",
			ClientSecretSealed:  sealOld("bot-csec"),
			SigningSecretSealed: sealOld("bot-ssec"),
			TokenSealed:         sealOld("xoxb-bot-token"),
		}},
	}

	// Verify without re-sealing leaves legacy secrets readable via KeyRing but unreadable by pureNewRing.
	verified, resealed, err := VerifyAndResealState(&st, newRing, false)
	if err != nil || verified != 9 || resealed != 0 {
		t.Fatalf("verify-only: verified=%d resealed=%d err=%v", verified, resealed, err)
	}
	if _, err := pureNewRing.Unseal(st.Installs[0].TokenSealed); err == nil {
		t.Fatalf("expected legacy ciphertext to fail under pureNewRing before reseal")
	}

	// Re-seal all 9 secrets under new primary key and confirm pureNewRing (with NO legacy key) decrypts all of them.
	verified, resealed, err = VerifyAndResealState(&st, newRing, true)
	if err != nil || verified != 9 || resealed != 9 {
		t.Fatalf("reseal: verified=%d resealed=%d err=%v", verified, resealed, err)
	}
	if got, err := pureNewRing.Unseal(st.Installs[0].TokenSealed); err != nil || got != "xoxb-workspace-token" {
		t.Fatalf("after reseal, pureNewRing.Unseal = (%q, %v)", got, err)
	}
	if got, err := pureNewRing.Unseal(st.Bots[0].TokenSealed); err != nil || got != "xoxb-bot-token" {
		t.Fatalf("after reseal, bot token = (%q, %v)", got, err)
	}
	// Re-running reseal is idempotent: 0 re-sealed on second pass.
	verified, resealed, err = VerifyAndResealState(&st, newRing, true)
	if err != nil || verified != 9 || resealed != 0 {
		t.Fatalf("second reseal pass: verified=%d resealed=%d err=%v", verified, resealed, err)
	}
}

func TestStandaloneServiceAndDeclarativeCommandsEndToEnd(t *testing.T) {
	const (
		extSecret  = "ext-hmac-secret"
		hostSecret = "host-token-secret"
	)
	slackAPI := &stubSlackAPI{}
	slackSrv := httptest.NewServer(slackAPI)
	defer slackSrv.Close()

	hostAPI := newFakeHostAPI(hostSecret)
	hostAPI.front["acme"] = "agent-ops/pi-1"
	hostAPI.asApp["agent-ops/pi-1"] = true
	hostAPI.style["acme"] = "Be concise."
	hostSrv := httptest.NewServer(hostAPI)
	defer hostSrv.Close()

	dbPath := filepath.Join(t.TempDir(), "slack.db")
	st, err := OpenDBStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	kr, err := NewKeyRing("standalone-slack-key")
	if err != nil {
		t.Fatal(err)
	}

	ext := &Ext{
		API:        slackSrv.URL,
		Store:      st,
		Sealer:     kr,
		PublicURL:  "https://ctx.example.com",
		UseV2State: true,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	httpHost := &HTTPHost{
		DefaultHostURL: hostSrv.URL,
		PublicBaseURL:  "https://ctx.example.com",
		TokenForOrg: func(_ context.Context, org string) (string, error) {
			return hostAPI.mintToken(org, ExtensionManifest().Needs), nil
		},
	}
	if err := ext.Init(httpHost); err != nil {
		t.Fatal(err)
	}

	svcSrv := httptest.NewServer(ext.ServiceHandler(ServiceConfig{Secret: extSecret}))
	defer svcSrv.Close()

	// Verify unsigned requests are rejected.
	resp, err := http.Get(svcSrv.URL + "/manifest")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned /manifest status=%d, want 401", resp.StatusCode)
	}

	// Fetch manifest through extensions.FetchManifest + construct RemoteBinding.
	fetched, err := extensions.FetchManifest(context.Background(), nil, svcSrv.URL, extSecret)
	if err != nil {
		t.Fatalf("FetchManifest: %v", err)
	}
	binding := extensions.NewRemoteBinding(extensions.RemoteConfig{
		URL:           svcSrv.URL,
		Manifest:      fetched,
		Secret:        extSecret,
		ApprovedNeeds: fetched.Needs,
		HostURL:       func() string { return hostSrv.URL },
		MintHostToken: func(org string) (string, error) { return hostAPI.mintToken(org, fetched.Needs), nil },
	})

	ctx := context.Background()
	caller := extensions.NewCaller("acme", "laptop", "", nil)

	// 1. Declarative `setup`: missing flags -> returns form step -> submit form -> returns open_and_wait!
	step1, err := binding.RunCommand(ctx, extensions.CommandRequest{
		Org:     "acme",
		Caller:  caller,
		Command: []string{"setup"},
		Flags:   map[string]any{"no-open": true},
	})
	if err != nil {
		t.Fatalf("setup step1: %v", err)
	}
	if len(step1.Steps) != 1 || step1.Steps[0].Kind != extensions.StepForm || step1.Steps[0].Continuation == "" {
		t.Fatalf("expected form step, got %+v", step1)
	}
	step2, err := binding.RunCommand(ctx, extensions.CommandRequest{
		Org:          "acme",
		Caller:       caller,
		Command:      []string{"setup"},
		Continuation: step1.Steps[0].Continuation,
		FormValues:   map[string]string{"name": "Acme Bot", "refresh_token": "xoxe-1-init"},
	})
	if err != nil {
		t.Fatalf("setup step2: %v", err)
	}
	var waitStep *extensions.CommandStep
	for i := range step2.Steps {
		if step2.Steps[i].Kind == extensions.StepOpenAndWait {
			waitStep = &step2.Steps[i]
		}
	}
	if waitStep == nil || !strings.Contains(waitStep.URL, "https://slack.com/oauth/v2/authorize") {
		t.Fatalf("expected open_and_wait with Slack authorize URL, got %+v", step2)
	}

	// Complete the OAuth callback via ForwardWebhook (exact same /v1/slack/oauth URL!).
	authURL := waitStep.URL
	idx := strings.Index(authURL, "state=")
	if idx < 0 {
		t.Fatalf("missing state in %s", authURL)
	}
	stateParam := authURL[idx+len("state="):]
	if amp := strings.IndexByte(stateParam, '&'); amp >= 0 {
		stateParam = stateParam[:amp]
	}
	oauthReq := httptest.NewRequest(http.MethodGet, "/v1/slack/oauth?code=good&state="+stateParam, nil)
	oauthRec := httptest.NewRecorder()
	if !binding.ForwardWebhook(oauthRec, oauthReq, "acme", "/oauth") {
		t.Fatalf("ForwardWebhook /oauth returned false")
	}
	if oauthRec.Code != http.StatusOK || !strings.Contains(oauthRec.Body.String(), "Slack connected") {
		t.Fatalf("oauth callback: code=%d body=%s", oauthRec.Code, oauthRec.Body.String())
	}

	// Poll setup continuation -> now reports Done=true!
	step3, err := binding.RunCommand(ctx, extensions.CommandRequest{
		Org:          "acme",
		Caller:       caller,
		Command:      []string{"setup"},
		Continuation: waitStep.Continuation,
		Poll:         true,
	})
	if err != nil || !step3.Done || !strings.Contains(step3.Steps[0].Text, "Connected org acme") {
		t.Fatalf("setup poll: err=%v resp=%+v", err, step3)
	}

	// 2. Summary reports connected.
	sum, ok := binding.Summary(ctx, "acme")
	if !ok || !sum.Connected || !strings.Contains(sum.Detail, "Acme") {
		t.Fatalf("Summary: ok=%v sum=%+v", ok, sum)
	}

	// 3. Send + ToolHandler (slack_read, message_slack, read_slack) over RemoteBinding.
	sendRes, perr := binding.Send(ctx, caller, "#deploys", "ship v2?", "Claude", "laptop/cc-1")
	if perr != nil || !sendRes.Delivered || !strings.HasPrefix(sendRes.ID, "slack:C0123ABCD/") {
		t.Fatalf("Send: res=%+v err=%v", sendRes, perr)
	}
	readOut, err := binding.CallTool(ctx, caller, "slack_read", json.RawMessage(`{"target":"#deploys","limit":5}`))
	if err != nil || !strings.Contains(readOut, "hello from slack") {
		t.Fatalf("CallTool(slack_read): err=%v out=%s", err, readOut)
	}
	pCaller := extensions.NewCaller("acme", "agent-ops", "", nil)
	msgOut, err := binding.CallTool(ctx, pCaller, "message_slack", json.RawMessage(`{"to":"C0123ABCD","text":"on it"}`))
	if err != nil || !strings.Contains(msgOut, "sent to channel C0123ABCD") {
		t.Fatalf("CallTool(message_slack): err=%v out=%s", err, msgOut)
	}
	pReadOut, err := binding.CallTool(ctx, pCaller, "read_slack", json.RawMessage(`{"channel":"C0123ABCD","limit":5}`))
	if err != nil || !strings.Contains(pReadOut, "hello from slack") {
		t.Fatalf("CallTool(read_slack): err=%v out=%s", err, pReadOut)
	}

	// 4. Inbound webhook via ForwardWebhook (/events/acme) delivers asynchronously back to core's Host API!
	_, threadTS, _ := strings.Cut(strings.TrimPrefix(sendRes.ID, "slack:"), "/")
	evBody, _ := json.Marshal(map[string]any{
		"type":     "event_callback",
		"team_id":  "T1",
		"event_id": "EvStandalone1",
		"event": map[string]any{
			"type":         "message",
			"user":         "U0000ALX",
			"text":         "go ahead and deploy",
			"channel":      "C0123ABCD",
			"channel_type": "channel",
			"ts":           "1700000001.000200",
			"thread_ts":    threadTS,
		},
	})
	whReq := httptest.NewRequest(http.MethodPost, "/v1/slack/events/acme", strings.NewReader(string(evBody)))
	for k, vs := range Sign("ssec-A0000001", evBody, time.Now()) {
		whReq.Header[k] = vs
	}
	whRec := httptest.NewRecorder()
	binding.ForwardWebhook(whRec, whReq, "acme", "/events/acme")
	if whRec.Code != http.StatusOK {
		t.Fatalf("webhook status=%d body=%s", whRec.Code, whRec.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		hostAPI.mu.Lock()
		n := len(hostAPI.deliveries)
		hostAPI.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	hostAPI.mu.Lock()
	defer hostAPI.mu.Unlock()
	if len(hostAPI.deliveries) != 1 || hostAPI.deliveries[0].Agent != "laptop/cc-1" || !strings.Contains(hostAPI.deliveries[0].Text, "go ahead and deploy") {
		t.Fatalf("expected async delivery to laptop/cc-1, got %+v", hostAPI.deliveries)
	}

	// 5. Declarative commands: status, access restricted/open/allow/remove, mode, bots list, disconnect.
	for _, tc := range []struct {
		cmd  []string
		args []string
		want string
	}{
		{[]string{"status"}, nil, "connected to Slack workspace Acme"},
		{[]string{"access", "restricted"}, nil, "only linked people reach agents"},
		{[]string{"access", "open"}, nil, "anyone in the Slack workspace can reach agents"},
		{[]string{"mode"}, []string{"auto"}, "auto mode"},
		{[]string{"bots", "list"}, nil, ""},
	} {
		out, err := binding.RunCommand(ctx, extensions.CommandRequest{Org: "acme", Caller: caller, Command: tc.cmd, Args: tc.args})
		if err != nil {
			t.Fatalf("RunCommand(%v): %v", tc.cmd, err)
		}
		if tc.want != "" && !strings.Contains(out.Steps[0].Text, tc.want) {
			t.Fatalf("RunCommand(%v) text=%q want %q", tc.cmd, out.Steps[0].Text, tc.want)
		}
	}

	// Disconnect via binding.
	was, err := binding.Disconnect(ctx, "acme")
	if err != nil || !was {
		t.Fatalf("Disconnect: was=%v err=%v", was, err)
	}
	sum, _ = binding.Summary(ctx, "acme")
	if sum.Connected {
		t.Fatalf("expected disconnected after Disconnect")
	}
}

func TestDBStoreClaimConflictAndOnceDedupe(t *testing.T) {
	st, err := OpenDBStore(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.Claim(Name, "T1", "acme"); err != nil {
		t.Fatal(err)
	}
	if err := st.Claim(Name, "T1", "acme"); err != nil {
		t.Fatalf("idempotent claim failed: %v", err)
	}
	if err := st.Claim(Name, "T1", "beta"); !errors.Is(err, extensions.ErrTaken) {
		t.Fatalf("expected ErrTaken, got %v", err)
	}
	if err := st.Release(Name, "T1", "acme"); err != nil {
		t.Fatal(err)
	}
	if err := st.Claim(Name, "T1", "beta"); err != nil {
		t.Fatalf("claim after release failed: %v", err)
	}

	if !st.Once("Ev1") {
		t.Fatalf("first Once(Ev1) should return true")
	}
	if st.Once("Ev1") {
		t.Fatalf("second Once(Ev1) should return false")
	}
	nowMs := time.Now().UnixMilli()
	if err := st.RecordOnce("EvOld", nowMs-int64((3*time.Hour)/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	recent, err := st.RecentOnce(nowMs - int64(time.Hour/time.Millisecond))
	if err != nil || len(recent) != 1 || recent[0].ID != "Ev1" {
		t.Fatalf("RecentOnce: %+v err=%v", recent, err)
	}
	if err := st.PruneOnce(nowMs - int64(time.Hour/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	all, _ := st.RecentOnce(0)
	if len(all) != 1 || all[0].ID != "Ev1" {
		t.Fatalf("after PruneOnce: %+v", all)
	}
}

func TestServiceHandlerRejectsEmptySecret(t *testing.T) {
	st, err := OpenDBStore(filepath.Join(t.TempDir(), "slack.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	kr, err := NewKeyRing("test-primary-key", "")
	if err != nil {
		t.Fatal(err)
	}
	ext := &Ext{Store: st, Sealer: kr, PublicURL: "https://core.test"}
	if err := ext.Init(&HTTPHost{PublicBaseURL: "https://core.test"}); err != nil {
		t.Fatal(err)
	}
	h := ext.ServiceHandler(ServiceConfig{})

	// /healthz remains readable for liveness probes.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200", rec.Code)
	}

	// All signed endpoints must fail closed with 401 when Secret is empty.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/manifest", ""},
		{http.MethodPost, "/send", `{"org":"acme"}`},
		{http.MethodPost, "/disconnect", `{"org":"acme"}`},
		{http.MethodPost, "/command", `{"org":"acme","command":["status"]}`},
		{http.MethodPost, "/admin/handover/export", `{"org":"acme"}`},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with empty secret = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}
}
