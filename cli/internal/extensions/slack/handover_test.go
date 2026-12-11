package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// cutoverFixture sets up:
//   - Legacy Slack Ext (using core DB + old CONTEXT_DROP_TOKEN_KEY + retiring shared Slack app)
//   - Standalone Slack Extension HTTP service (using its OWN DB + new CONTEXT_DROP_SLACK_TOKEN_KEY
//     with legacy key in KeyRing + signed HTTP protocol + HTTPHost calling fakeHostAPI)
//   - HandoverCoordinator + CutoverRouter wiring both behind the exact same /v1/slack/* URLs!
type cutoverFixture struct {
	slackAPI  *stubSlackAPI
	hostAPI   *fakeHostAPI
	legacy    *Ext
	target    *Ext
	router    *CutoverRouter
	handover  *HandoverCoordinator
	mux       *http.ServeMux
	oldKey    *KeyRing
	newKey    *KeyRing
	pureNew   *KeyRing
	legacyDB  *DBStore
	targetDB  *DBStore
	cleanupFn func()
}

// localMemHost implements SlackHost for Legacy in-process tests, recording into the same fakeHostAPI
// so assertions see deliveries from BOTH Legacy and standalone Target uniformly.
type bridgeSlackHost struct {
	api       *fakeHostAPI
	publicURL string
}

func (b *bridgeSlackHost) Deliver(_ context.Context, org, agent, text, from string) *pool.Error {
	b.api.mu.Lock()
	b.api.deliveries = append(b.api.deliveries, deliveredMsg{Org: org, Agent: agent, Text: text, From: from})
	b.api.mu.Unlock()
	return nil
}
func (b *bridgeSlackHost) DeliverWatched(_ context.Context, org, agent, text, from string, _ extensions.Watch, _ ...pool.Attachment) *pool.Error {
	b.api.mu.Lock()
	b.api.deliveries = append(b.api.deliveries, deliveredMsg{Org: org, Agent: agent, Text: text, From: from, Watched: true})
	b.api.mu.Unlock()
	return nil
}
func (b *bridgeSlackHost) Ask(_ context.Context, _, _, q, _ string) (string, *pool.Error) {
	b.api.mu.Lock()
	b.api.asks = append(b.api.asks, q)
	b.api.mu.Unlock()
	return "42", nil
}
func (b *bridgeSlackHost) Address(_ context.Context, _, addr string) (string, *pool.Error) {
	if addr == "agent-ops" {
		return "agent-ops/pi-1", nil
	}
	return addr, nil
}
func (b *bridgeSlackHost) AgentName(_ context.Context, _, ag string) string { return ag }
func (b *bridgeSlackHost) MachinePhoto(_ context.Context, _, m string) string {
	b.api.mu.Lock()
	defer b.api.mu.Unlock()
	return b.api.machinePhoto[m]
}
func (b *bridgeSlackHost) Front(_ context.Context, org string, _ extensions.Sender) (string, bool) {
	b.api.mu.Lock()
	defer b.api.mu.Unlock()
	ag, ok := b.api.front[org]
	return ag, ok
}
func (b *bridgeSlackHost) AsApp(_ context.Context, _, ag string) bool {
	b.api.mu.Lock()
	defer b.api.mu.Unlock()
	return b.api.asApp[ag]
}
func (b *bridgeSlackHost) Reached(_ context.Context, org, ag, ch string) {
	b.api.mu.Lock()
	b.api.reached = append(b.api.reached, org+":"+ag+":"+ch)
	b.api.mu.Unlock()
}
func (b *bridgeSlackHost) Listeners(_ context.Context, _ string, _ extensions.Sender) []extensions.Listener {
	return nil
}
func (b *bridgeSlackHost) MayReach(_ context.Context, _, _ string, _ extensions.Reach) error {
	return nil
}
func (b *bridgeSlackHost) Style(_ context.Context, org string) string {
	b.api.mu.Lock()
	defer b.api.mu.Unlock()
	return b.api.style[org]
}
func (b *bridgeSlackHost) HasOrg(_ context.Context, org string) bool {
	b.api.mu.Lock()
	defer b.api.mu.Unlock()
	return b.api.orgs[org]
}
func (b *bridgeSlackHost) Approved(_ http.ResponseWriter, _ *http.Request, _ extensions.Caller, _, _ string) bool {
	return true
}
func (b *bridgeSlackHost) CheckApproval(_ context.Context, _ extensions.Caller, _, _ string) (*ApprovalChallenge, error) {
	return nil, nil
}
func (b *bridgeSlackHost) Connection(_ context.Context, _ *http.Request, org, _, _, ws string, _ bool) {
	b.api.mu.Lock()
	b.api.connections = append(b.api.connections, org+":"+ws)
	b.api.mu.Unlock()
}
func (b *bridgeSlackHost) PublicURL() string                               { return b.publicURL }
func (b *bridgeSlackHost) HandOff(http.ResponseWriter, *http.Request) bool { return false }
func (b *bridgeSlackHost) Log() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newCutoverFixture(t *testing.T) *cutoverFixture {
	t.Helper()
	const (
		extSecret  = "cutover-ext-secret"
		hostSecret = "cutover-host-secret"
		oldKeyStr  = "old-core-token-key"
		newKeyStr  = "new-slack-service-key"
	)

	slackAPI := &stubSlackAPI{}
	slackSrv := httptest.NewServer(slackAPI)

	hostAPI := newFakeHostAPI(hostSecret)
	hostAPI.orgs["shared-org"] = true
	hostSrv := httptest.NewServer(hostAPI)

	dir := t.TempDir()
	coreDB, err := db.Open(filepath.Join(dir, "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	legacyStore, err := NewDBStore(coreDB)
	if err != nil {
		t.Fatal(err)
	}
	handoverStore, err := NewHandoverStore(coreDB)
	if err != nil {
		t.Fatal(err)
	}

	targetStore, err := OpenDBStore(filepath.Join(dir, "slack-ext.db"))
	if err != nil {
		t.Fatal(err)
	}

	oldKey, _ := NewKeyRing(oldKeyStr)
	newKey, _ := NewKeyRing(newKeyStr, oldKeyStr)
	pureNew, _ := NewKeyRing(newKeyStr)

	legacy := &Ext{
		ClientID:      "shared-cid",
		ClientSecret:  "shared-csec",
		SigningSecret: "shared-ssec",
		API:           slackSrv.URL,
		Store:         legacyStore,
		Sealer:        oldKey,
		PublicURL:     "https://ctx.example.com",
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if err := legacy.Init(&bridgeSlackHost{api: hostAPI, publicURL: "https://ctx.example.com"}); err != nil {
		t.Fatal(err)
	}

	target := &Ext{
		API:        slackSrv.URL,
		Store:      targetStore,
		Sealer:     newKey,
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
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if err := target.Init(httpHost); err != nil {
		t.Fatal(err)
	}

	// Serve Target over real signed HTTP as a standalone extension service!
	svcSrv := httptest.NewServer(target.ServiceHandler(ServiceConfig{Secret: extSecret}))
	binding := extensions.NewRemoteBinding(extensions.RemoteConfig{
		URL:           svcSrv.URL,
		Manifest:      target.Manifest(),
		Secret:        extSecret,
		ApprovedNeeds: target.Manifest().Needs,
		HostURL:       func() string { return hostSrv.URL },
		MintHostToken: func(org string) (string, error) { return hostAPI.mintToken(org, target.Manifest().Needs), nil },
	})
	remoteClient := &RemoteServiceClient{
		URL:           svcSrv.URL,
		Secret:        extSecret,
		HostURL:       func() string { return hostSrv.URL },
		MintHostToken: func(org string) (string, error) { return hostAPI.mintToken(org, target.Manifest().Needs), nil },
	}

	coord := &HandoverCoordinator{
		Legacy:       legacy,
		Target:       remoteClient,
		Store:        handoverStore,
		TargetSealer: newKey,
	}
	router := &CutoverRouter{
		Legacy:      legacy,
		Target:      binding,
		TargetExtra: remoteClient,
		Handover:    coord,
	}

	mux := http.NewServeMux()
	router.Public(mux)
	mux.HandleFunc("GET /v1/slack/oauth", router.handleOAuth)
	mux.HandleFunc("GET /v1/slack/link", router.handleLink)

	f := &cutoverFixture{
		slackAPI: slackAPI,
		hostAPI:  hostAPI,
		legacy:   legacy,
		target:   target,
		router:   router,
		handover: coord,
		mux:      mux,
		oldKey:   oldKey,
		newKey:   newKey,
		pureNew:  pureNew,
		legacyDB: legacyStore,
		targetDB: targetStore,
		cleanupFn: func() {
			svcSrv.Close()
			hostSrv.Close()
			slackSrv.Close()
			_ = targetStore.Close()
			_ = coreDB.Close()
		},
	}
	t.Cleanup(f.cleanupFn)
	return f
}

func (f *cutoverFixture) seedOwnAppOrg(t *testing.T, org, appID, teamID, teamName, signingSecret, botToken, agentID string) {
	t.Helper()
	if _, err := f.legacy.saveApp(org, "laptop", org+" App", App{
		ID: appID, ClientID: "cid-" + org, ClientSecret: "csec-" + org, SigningSecret: signingSecret,
	}); err != nil {
		t.Fatal(err)
	}
	sigSealed, err := f.oldKey.Seal(signingSecret)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.legacy.Connect(Workspace{
		Org: org, TeamID: teamID, TeamName: teamName, BotUserID: "U0BOT" + teamID,
		AppID: appID, SigningSealed: sigSealed, InstalledBy: "laptop",
	}, botToken); err != nil {
		t.Fatal(err)
	}
	if err := f.legacy.addMember(Member{Org: org, UserID: "U0000ALX", Name: "Alex", AddedBy: "laptop"}); err != nil {
		t.Fatal(err)
	}
	if err := f.legacy.route(org, "C0123ABCD", "1700000000.000100", agentID); err != nil {
		t.Fatal(err)
	}
}

func (f *cutoverFixture) seedOrgBot(t *testing.T, org, botAppID, botName, teamID, signingSecret, botToken, agentID string) {
	t.Helper()
	csec, _ := f.oldKey.Seal("bot-csec-" + botAppID)
	ssec, _ := f.oldKey.Seal(signingSecret)
	tok, _ := f.oldKey.Seal(botToken)
	if err := f.legacy.store.Claim(appKey, botAppID, org); err != nil {
		t.Fatal(err)
	}
	if err := f.legacy.update(org, func(st *state) error {
		st.Bots = append(st.Bots, Bot{
			AppID: botAppID, Name: botName, Agent: agentID,
			ClientID: "bcid-" + botAppID, ClientSecretSealed: csec, SigningSecretSealed: ssec,
			TokenSealed: tok, BotUserID: "U0BOT" + botAppID, TeamID: teamID,
			Scopes: botScopes, Asks: botScopes, CreatedBy: "laptop", CreatedAt: time.Now().UTC(),
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *cutoverFixture) postSignedEvent(path, signingSecret, teamID, eventID, text, threadTS string) *httptest.ResponseRecorder {
	evBody, _ := json.Marshal(map[string]any{
		"type":     "event_callback",
		"team_id":  teamID,
		"event_id": eventID,
		"event": map[string]any{
			"type":         "message",
			"user":         "U0000ALX",
			"text":         text,
			"channel":      "C0123ABCD",
			"channel_type": "channel",
			"ts":           "1700000001.000200",
			"thread_ts":    threadTS,
		},
	})
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(evBody)))
	for k, vs := range Sign(signingSecret, evBody, time.Now()) {
		req.Header[k] = vs
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	return rec
}

func (f *cutoverFixture) waitDeliveries(t *testing.T, want int) []deliveredMsg {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		f.hostAPI.mu.Lock()
		n := len(f.hostAPI.deliveries)
		f.hostAPI.mu.Unlock()
		if n >= want {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.hostAPI.mu.Lock()
	defer f.hostAPI.mu.Unlock()
	out := make([]deliveredMsg, len(f.hostAPI.deliveries))
	copy(out, f.hostAPI.deliveries)
	return out
}

func TestHandoverSideBySideMigratedUnmigratedAndSharedApp(t *testing.T) {
	f := newCutoverFixture(t)
	ctx := context.Background()

	// Seed 3 orgs on Legacy:
	// 1. acme: own Slack app + persistent agent bot -> WILL BE MIGRATED
	// 2. beta: own Slack app -> STAYS UN-MIGRATED (side by side)
	// 3. shared-org: retiring shared Slack app (AppID == "") -> MUST STAY ON LEGACY
	f.seedOwnAppOrg(t, "acme", "A_ACME", "T_ACME", "Acme", "ssec-acme", "xoxb-acme-tok", "laptop/cc-acme")
	f.seedOrgBot(t, "acme", "A_BOT_OPS", "ops", "T_ACME", "ssec-bot-ops", "xoxb-bot-ops", "agent-ops/pi-1")
	f.seedOwnAppOrg(t, "beta", "A_BETA", "T_BETA", "Beta", "ssec-beta", "xoxb-beta-tok", "laptop/cc-beta")

	// Seed shared-org on retiring shared app (no OrgApp, Install.AppID == "").
	if err := f.legacy.Connect(Workspace{
		Org: "shared-org", TeamID: "T_SHARED", TeamName: "SharedCo", BotUserID: "U0SHARED", InstalledBy: "laptop",
	}, "xoxb-shared-tok"); err != nil {
		t.Fatal(err)
	}
	if err := f.legacy.route("shared-org", "C0123ABCD", "1700000000.000100", "laptop/cc-shared"); err != nil {
		t.Fatal(err)
	}

	// Shared-app org MUST be refused by Stage and Flip.
	if _, err := f.handover.Stage(ctx, "shared-org", ImportOptions{Reseal: true}); !errors.Is(err, ErrSharedApp) {
		t.Fatalf("Stage(shared-org) = %v, want ErrSharedApp", err)
	}
	if _, err := f.handover.Flip(ctx, "shared-org", ImportOptions{Reseal: true}); !errors.Is(err, ErrSharedApp) {
		t.Fatalf("Flip(shared-org) = %v, want ErrSharedApp", err)
	}

	// Mint an in-flight OAuth user-connect state on Legacy BEFORE acme flips (sealed with old key).
	inFlightState, err := f.legacy.state("connect", "acme", "laptop", time.Now().Add(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	// Stage acme (copies & re-seals under new key while Legacy still serves acme).
	staged, err := f.handover.Stage(ctx, "acme", ImportOptions{Reseal: true})
	if err != nil {
		t.Fatalf("Stage(acme): %v", err)
	}
	if staged.Phase != PhaseCopying || staged.ResealedSecrets == 0 {
		t.Fatalf("unexpected staged record: %+v", staged)
	}
	if f.handover.IsFlipped("acme") {
		t.Fatalf("acme must not be flipped during PhaseCopying")
	}

	// While acme is in PhaseCopying, a new thread route AND an event arrive on Legacy!
	// The final delta sync during Flip must capture BOTH the new route and the event_id!
	if err := f.legacy.route("acme", "C0123ABCD", "1700000099.000999", "laptop/cc-delta"); err != nil {
		t.Fatal(err)
	}
	recPre := f.postSignedEvent("/v1/slack/events/acme", "ssec-acme", "T_ACME", "EvBeforeFlip", "before flip", "1700000000.000100")
	if recPre.Code != http.StatusOK {
		t.Fatalf("pre-flip event status=%d", recPre.Code)
	}
	f.waitDeliveries(t, 1)

	// Flip acme atomically to standalone Slack service!
	flipped, err := f.handover.Flip(ctx, "acme", ImportOptions{Reseal: true})
	if err != nil {
		t.Fatalf("Flip(acme): %v", err)
	}
	if flipped.Phase != PhaseFlipped || !f.handover.IsFlipped("acme") {
		t.Fatalf("expected acme flipped, got %+v", flipped)
	}
	// Flip is idempotent.
	flipped2, err := f.handover.Flip(ctx, "acme", ImportOptions{Reseal: true})
	if err != nil || flipped2.Phase != PhaseFlipped {
		t.Fatalf("idempotent Flip(acme): err=%v rec=%+v", err, flipped2)
	}

	// Confirm every secret in Target's DB for acme is now sealed under the NEW key (0 legacy secrets).
	vr, err := f.target.VerifyOrg(ctx, "acme")
	if err != nil || !vr.Present || !vr.Installed || vr.LegacySecrets != 0 || vr.VerifiedSecrets < 7 {
		t.Fatalf("VerifyOrg(acme): vr=%+v err=%v", vr, err)
	}
	// And beta is NOT in Target's DB at all (un-migrated org stays on Legacy!).
	if f.handover.IsFlipped("beta") {
		t.Fatalf("beta must stay un-migrated")
	}
	if _, ok, _ := f.targetDB.GetRaw("beta"); ok {
		t.Fatalf("beta should not be in target DB")
	}

	// 1. Slack retries EvBeforeFlip AFTER acme flipped -> MUST NOT duplicate delivery!
	recRetry := f.postSignedEvent("/v1/slack/events/acme", "ssec-acme", "T_ACME", "EvBeforeFlip", "before flip", "1700000000.000100")
	if recRetry.Code != http.StatusOK {
		t.Fatalf("retry event status=%d", recRetry.Code)
	}
	time.Sleep(80 * time.Millisecond)
	if got := f.waitDeliveries(t, 1); len(got) != 1 {
		t.Fatalf("duplicate delivery after flip! got %d deliveries: %+v", len(got), got)
	}

	// 2. New event on delta-synced route reaches laptop/cc-delta through standalone Target!
	recDelta := f.postSignedEvent("/v1/slack/events/acme", "ssec-acme", "T_ACME", "EvAfterFlipDelta", "post flip delta", "1700000099.000999")
	if recDelta.Code != http.StatusOK {
		t.Fatalf("post-flip delta event status=%d", recDelta.Code)
	}
	deliv := f.waitDeliveries(t, 2)
	if deliv[1].Org != "acme" || deliv[1].Agent != "laptop/cc-delta" || !strings.Contains(deliv[1].Text, "post flip delta") {
		t.Fatalf("expected delta delivery to laptop/cc-delta, got %+v", deliv[1])
	}

	// 3. Migrated org's per-agent bot (/v1/slack/bots/events/A_BOT_OPS) delivers via standalone Target!
	botBody, _ := json.Marshal(map[string]any{
		"type":       "event_callback",
		"team_id":    "T_ACME",
		"api_app_id": "A_BOT_OPS",
		"event_id":   "EvBotAfterFlip",
		"event": map[string]any{
			"type":         "app_mention",
			"user":         "U0000ALX",
			"text":         "<@U0BOTA_BOT_OPS> check deploys",
			"channel":      "C0123ABCD",
			"channel_type": "channel",
			"ts":           "1700000002.000300",
		},
	})
	botReq := httptest.NewRequest(http.MethodPost, "/v1/slack/bots/events/A_BOT_OPS", strings.NewReader(string(botBody)))
	for k, vs := range Sign("ssec-bot-ops", botBody, time.Now()) {
		botReq.Header[k] = vs
	}
	botRec := httptest.NewRecorder()
	f.mux.ServeHTTP(botRec, botReq)
	if botRec.Code != http.StatusOK {
		t.Fatalf("bot webhook after flip: status=%d body=%s", botRec.Code, botRec.Body.String())
	}
	deliv = f.waitDeliveries(t, 3)
	if deliv[2].Agent != "agent-ops/pi-1" || !strings.Contains(deliv[2].Text, "check deploys") {
		t.Fatalf("expected bot delivery to agent-ops/pi-1, got %+v", deliv[2])
	}

	// 4. Un-migrated org (beta) continues serving on Legacy side-by-side!
	recBeta := f.postSignedEvent("/v1/slack/events/beta", "ssec-beta", "T_BETA", "EvBetaLegacy", "hello beta", "1700000000.000100")
	if recBeta.Code != http.StatusOK {
		t.Fatalf("beta event status=%d", recBeta.Code)
	}
	deliv = f.waitDeliveries(t, 4)
	if deliv[3].Org != "beta" || deliv[3].Agent != "laptop/cc-beta" {
		t.Fatalf("expected beta delivery on legacy, got %+v", deliv[3])
	}

	// 5. Retiring shared-app org keeps serving on POST /v1/slack/events!
	recShared := f.postSignedEvent("/v1/slack/events", "shared-ssec", "T_SHARED", "EvSharedLegacy", "hello shared", "1700000000.000100")
	if recShared.Code != http.StatusOK {
		t.Fatalf("shared event status=%d", recShared.Code)
	}
	deliv = f.waitDeliveries(t, 5)
	if deliv[4].Org != "shared-org" || deliv[4].Agent != "laptop/cc-shared" {
		t.Fatalf("expected shared-org delivery on legacy, got %+v", deliv[4])
	}

	// 6. Pre-flip in-flight OAuth link (sealed under old key) STILL works on standalone Target after flip!
	linkReq := httptest.NewRequest(http.MethodGet, "/v1/slack/link?state="+url.QueryEscape(inFlightState), nil)
	linkRec := httptest.NewRecorder()
	f.mux.ServeHTTP(linkRec, linkReq)
	if linkRec.Code != http.StatusOK || !strings.Contains(linkRec.Body.String(), "Link your Slack account") {
		t.Fatalf("in-flight pre-flip link failed after flip: status=%d body=%s", linkRec.Code, linkRec.Body.String())
	}

	// 7. New v2:<org>: OAuth link minted by Target (sealed with new key core doesn't have!) routes cleanly!
	v2State, err := f.target.state("connect", "acme", "laptop", time.Now().Add(10*time.Minute))
	if err != nil || !strings.HasPrefix(v2State, "v2:acme:") {
		t.Fatalf("expected v2:acme: state, got %q err=%v", v2State, err)
	}
	v2Req := httptest.NewRequest(http.MethodGet, "/v1/slack/link?state="+url.QueryEscape(v2State), nil)
	v2Rec := httptest.NewRecorder()
	f.mux.ServeHTTP(v2Rec, v2Req)
	if v2Rec.Code != http.StatusOK || !strings.Contains(v2Rec.Body.String(), "Link your Slack account") {
		t.Fatalf("v2 link routing failed: status=%d body=%s", v2Rec.Code, v2Rec.Body.String())
	}

	// 8. Send through CutoverRouter works for BOTH migrated acme (Target) and un-migrated beta (Legacy)!
	resAcme, perr := f.router.Send(ctx, extensions.NewCaller("acme", "laptop", "", nil), "#deploys", "hi from migrated acme", "Claude", "laptop/cc-acme")
	if perr != nil || !resAcme.Delivered {
		t.Fatalf("router.Send(acme): res=%+v err=%v", resAcme, perr)
	}
	resBeta, perr := f.router.Send(ctx, extensions.NewCaller("beta", "laptop", "", nil), "#deploys", "hi from legacy beta", "Claude", "laptop/cc-beta")
	if perr != nil || !resBeta.Delivered {
		t.Fatalf("router.Send(beta): res=%+v err=%v", resBeta, perr)
	}

	// 9. Reversibility: add a route on Target while flipped, then Rollback(acme) -> reverts to Legacy
	//    AND preserves the route created while flipped!
	if err := f.target.route("acme", "C0123ABCD", "1700000555.000555", "laptop/cc-postflip"); err != nil {
		t.Fatal(err)
	}
	rolled, err := f.handover.Rollback(ctx, "acme", false)
	if err != nil || rolled.Phase != PhaseLegacy || f.handover.IsFlipped("acme") {
		t.Fatalf("Rollback(acme): rec=%+v err=%v", rolled, err)
	}
	if routed := f.legacy.routed("acme", "C0123ABCD", "1700000555.000555"); len(routed) != 1 || routed[0] != "laptop/cc-postflip" {
		t.Fatalf("post-flip route not preserved on rollback: %v", routed)
	}

	// 10. Re-flip & Confirm: Confirm verifies integrity, prevents unforced rollback, and purges only acme's legacy state!
	if _, err := f.handover.Flip(ctx, "acme", ImportOptions{Reseal: true}); err != nil {
		t.Fatalf("re-Flip(acme): %v", err)
	}
	conf, cvr, err := f.handover.Confirm(ctx, "acme", true)
	if err != nil || conf.Phase != PhaseConfirmed || !cvr.Installed {
		t.Fatalf("Confirm(acme): rec=%+v vr=%+v err=%v", conf, cvr, err)
	}
	if _, err := f.handover.Rollback(ctx, "acme", false); !errors.Is(err, ErrConfirmed) {
		t.Fatalf("unforced rollback after Confirm: err=%v, want ErrConfirmed", err)
	}
	// Legacy purged acme, but beta is untouched!
	if _, ok, _ := f.legacyDB.GetRaw("acme"); ok {
		t.Fatalf("expected acme legacy state purged after confirm(purgeLegacy=true)")
	}
	if _, ok, _ := f.legacyDB.GetRaw("beta"); !ok {
		t.Fatalf("un-migrated beta legacy state must remain intact")
	}
}

// TestHandoverEventsDuringFlipNoDropsOrDuplicates fires a burst of concurrent Slack webhook events
// (plus duplicate retries of each event) right across Flip(acme) and proves every unique event is
// delivered EXACTLY ONCE — zero dropped, zero duplicated.
func TestHandoverEventsDuringFlipNoDropsOrDuplicates(t *testing.T) {
	f := newCutoverFixture(t)
	ctx := context.Background()
	f.seedOwnAppOrg(t, "acme", "A_ACME", "T_ACME", "Acme", "ssec-acme", "xoxb-acme-tok", "laptop/cc-acme")

	if _, err := f.handover.Stage(ctx, "acme", ImportOptions{Reseal: true}); err != nil {
		t.Fatalf("Stage: %v", err)
	}

	const totalEvents = 12
	var wg sync.WaitGroup
	flipCh := make(chan error, 1)

	for i := range totalEvents {
		evID := fmt.Sprintf("EvBurst-%02d", i)
		text := fmt.Sprintf("burst message %02d", i)
		wg.Add(1)
		go func(idx int, id, msg string) {
			defer wg.Done()
			// Stagger slightly so events land before, during, and after the flip.
			time.Sleep(time.Duration(idx*3) * time.Millisecond)
			rec := f.postSignedEvent("/v1/slack/events/acme", "ssec-acme", "T_ACME", id, msg, "1700000000.000100")
			if rec.Code != http.StatusOK {
				t.Errorf("event %s returned status %d", id, rec.Code)
			}
			// Simulate Slack retrying the same event slightly later (often crossing the flip!).
			time.Sleep(15 * time.Millisecond)
			rec2 := f.postSignedEvent("/v1/slack/events/acme", "ssec-acme", "T_ACME", id, msg, "1700000000.000100")
			if rec2.Code != http.StatusOK {
				t.Errorf("retry %s returned status %d", id, rec2.Code)
			}
		}(i, evID, text)
	}

	// Trigger Flip right in the middle of the event burst!
	time.Sleep(12 * time.Millisecond)
	go func() {
		_, err := f.handover.Flip(ctx, "acme", ImportOptions{Reseal: true})
		flipCh <- err
	}()

	wg.Wait()
	if err := <-flipCh; err != nil {
		t.Fatalf("Flip during burst failed: %v", err)
	}

	deliv := f.waitDeliveries(t, totalEvents)
	// Give any stray duplicate goroutines a moment to surface if buggy.
	time.Sleep(100 * time.Millisecond)
	f.hostAPI.mu.Lock()
	all := append([]deliveredMsg(nil), f.hostAPI.deliveries...)
	f.hostAPI.mu.Unlock()
	_ = deliv

	counts := map[string]int{}
	for _, d := range all {
		for i := range totalEvents {
			needle := fmt.Sprintf("burst message %02d", i)
			if strings.Contains(d.Text, needle) {
				counts[needle]++
			}
		}
	}
	for i := range totalEvents {
		needle := fmt.Sprintf("burst message %02d", i)
		if counts[needle] != 1 {
			t.Errorf("%q delivered %d times, want exactly 1 (zero drops, zero duplicates)", needle, counts[needle])
		}
	}
	if len(all) != totalEvents {
		t.Fatalf("total deliveries=%d, want %d", len(all), totalEvents)
	}
}

// TestHandoverRemoteRollbackWithoutTargetSealerAndStatusForwarding proves:
//  1. When core has TargetSealer == nil (separate process without CONTEXT_DROP_SLACK_TOKEN_KEY),
//     Rollback requests reseal_to_legacy from the remote Slack service so post-flip routes survive
//     and secrets remain readable under core's legacy CONTEXT_DROP_TOKEN_KEY.
//  2. Legacy org HTTP routes (/v1/{org}/slack/status) on CutoverRouter forward to the remote
//     Target when flipped instead of falling back to Legacy.
func TestHandoverRemoteRollbackWithoutTargetSealerAndStatusForwarding(t *testing.T) {
	f := newCutoverFixture(t)
	ctx := context.Background()
	f.handover.TargetSealer = nil // Core does not possess Target's new primary key.
	f.seedOwnAppOrg(t, "acme", "A_ACME", "T_ACME", "Acme", "ssec-acme", "xoxb-acme-tok", "laptop/cc-acme")

	if _, err := f.handover.Flip(ctx, "acme", ImportOptions{Reseal: true}); err != nil {
		t.Fatalf("Flip(acme): %v", err)
	}
	// Mutate Target while flipped (new thread route), and verify /status forwards to Target.
	if err := f.target.route("acme", "C0123ABCD", "1700000777.000777", "laptop/cc-while-flipped"); err != nil {
		t.Fatal(err)
	}
	if err := f.legacyDB.DeleteOrg("acme"); err != nil {
		t.Fatal(err)
	}
	statusReq := httptest.NewRequest(http.MethodPost, "/v1/acme/slack/status", strings.NewReader("{}"))
	statusRec := httptest.NewRecorder()
	f.router.routeOrgHTTP("status", (*Ext).handleStatus)(statusRec, statusReq, extensions.NewCaller("acme", "laptop", "", nil))
	if statusRec.Code != http.StatusOK || !strings.Contains(statusRec.Body.String(), `"team":"Acme"`) {
		t.Fatalf("flipped /slack/status = %d %s, want 200 with team Acme from remote Target", statusRec.Code, statusRec.Body.String())
	}

	// Rollback without TargetSealer: Target re-seals secrets back under legacy key and Legacy imports cleanly.
	if _, err := f.handover.Rollback(ctx, "acme", false); err != nil {
		t.Fatalf("Rollback(acme): %v", err)
	}
	if routed := f.legacy.routed("acme", "C0123ABCD", "1700000777.000777"); len(routed) != 1 || routed[0] != "laptop/cc-while-flipped" {
		t.Fatalf("post-flip route lost on remote rollback: %v", routed)
	}
	if _, tok, err := f.legacy.workspace("acme"); err != nil || tok != "xoxb-acme-tok" {
		t.Fatalf("legacy workspace after remote rollback: tok=%q err=%v", tok, err)
	}
}

func TestRollbackFailsClosedWithoutLegacyKeyOrFailedImport(t *testing.T) {
	f := newCutoverFixture(t)
	ctx := context.Background()
	f.handover.TargetSealer = nil
	f.seedOwnAppOrg(t, "acme", "A_ACME", "T_ACME", "Acme", "ssec-acme", "xoxb-acme-tok", "laptop/cc-acme")

	if _, err := f.handover.Flip(ctx, "acme", ImportOptions{Reseal: true}); err != nil {
		t.Fatalf("Flip(acme): %v", err)
	}
	// Add post-flip route on Target.
	if err := f.target.route("acme", "C0123ABCD", "1700000888.000888", "laptop/cc-postflip"); err != nil {
		t.Fatal(err)
	}

	// Simulate remote Slack service running without CONTEXT_DROP_LEGACY_TOKEN_KEY.
	f.target.sealer = f.pureNew

	// ExportOrgForRollback must fail rather than returning HTTP 200 with new-key secrets.
	if _, err := f.router.TargetExtra.ExportOrgForRollback(ctx, "acme"); err == nil {
		t.Fatal("ExportOrgForRollback succeeded without LegacySealer configured")
	}

	// Rollback must fail, record LastError, and keep acme in PhaseFlipped so Target keeps serving it.
	rec, err := f.handover.Rollback(ctx, "acme", false)
	if err == nil {
		t.Fatalf("Rollback succeeded without legacy key; rec=%+v", rec)
	}
	status, err := f.handover.Status("acme")
	if err != nil {
		t.Fatal(err)
	}
	if status.Phase != PhaseFlipped || status.LastError == "" {
		t.Fatalf("after failed rollback: status=%+v, want PhaseFlipped with LastError", status)
	}
	if !f.handover.IsFlipped("acme") {
		t.Fatal("acme should remain flipped after failed rollback")
	}

	// Confirm with purgeLegacy=true, then force-rollback while legacy key is still missing:
	// must NOT transition to PhaseLegacy (which would leave acme with nothing serving Slack).
	if _, _, err := f.handover.Confirm(ctx, "acme", true); err != nil {
		t.Fatalf("Confirm(acme, purgeLegacy=true): %v", err)
	}
	if _, err := f.handover.Rollback(ctx, "acme", true); err == nil {
		t.Fatal("forced Rollback after purgeLegacy succeeded without legacy key")
	}
	status, err = f.handover.Status("acme")
	if err != nil {
		t.Fatal(err)
	}
	if status.Phase != PhaseConfirmed || status.LastError == "" {
		t.Fatalf("after failed forced rollback: status=%+v, want PhaseConfirmed with LastError", status)
	}

	// Once legacy key is restored on Target, retrying Rollback succeeds and restores post-flip state to Legacy.
	f.target.sealer = f.newKey
	rolled, err := f.handover.Rollback(ctx, "acme", true)
	if err != nil {
		t.Fatalf("retry Rollback after restoring legacy key: %v", err)
	}
	if rolled.Phase != PhaseLegacy || rolled.LastError != "" {
		t.Fatalf("rolled = %+v, want PhaseLegacy with empty LastError", rolled)
	}
	if routed := f.legacy.routed("acme", "C0123ABCD", "1700000888.000888"); len(routed) != 1 || routed[0] != "laptop/cc-postflip" {
		t.Fatalf("post-flip route missing after retried rollback: %v", routed)
	}
	if _, tok, err := f.legacy.workspace("acme"); err != nil || tok != "xoxb-acme-tok" {
		t.Fatalf("legacy workspace after retried rollback: tok=%q err=%v", tok, err)
	}
}

func TestRollbackFailsClosedWhenLegacyImportFails(t *testing.T) {
	f := newCutoverFixture(t)
	ctx := context.Background()
	f.handover.TargetSealer = nil
	f.seedOwnAppOrg(t, "acme", "A_ACME", "T_ACME", "Acme", "ssec-acme", "xoxb-acme-tok", "laptop/cc-acme")

	if _, err := f.handover.Flip(ctx, "acme", ImportOptions{Reseal: true}); err != nil {
		t.Fatalf("Flip(acme): %v", err)
	}
	// Simulate another org claiming T_ACME in legacy DB so Legacy.ImportOrg fails on key claim conflict.
	if err := f.legacyDB.DeleteOrg("acme"); err != nil {
		t.Fatal(err)
	}
	if err := f.legacyDB.Claim(Name, "T_ACME", "other-org"); err != nil {
		t.Fatal(err)
	}

	if _, err := f.handover.Rollback(ctx, "acme", false); err == nil {
		t.Fatal("Rollback succeeded even though Legacy.ImportOrg failed")
	}
	status, err := f.handover.Status("acme")
	if err != nil {
		t.Fatal(err)
	}
	if status.Phase != PhaseFlipped || status.LastError == "" {
		t.Fatalf("after failed legacy import: status=%+v, want PhaseFlipped with LastError", status)
	}
}

func TestConfirmRejectsMissingTargetStateAndPreservesLegacy(t *testing.T) {
	f := newCutoverFixture(t)
	ctx := context.Background()
	f.seedOwnAppOrg(t, "acme", "A_ACME", "T_ACME", "Acme", "ssec-acme", "xoxb-acme-tok", "laptop/cc-acme")

	if _, err := f.handover.Flip(ctx, "acme", ImportOptions{Reseal: true}); err != nil {
		t.Fatalf("Flip(acme): %v", err)
	}
	// Simulate target state missing for acme before Confirm(..., purgeLegacy=true).
	if err := f.targetDB.DeleteOrg("acme"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.handover.Confirm(ctx, "acme", true); err == nil {
		t.Fatal("Confirm succeeded when org state was absent on Target")
	}
	// Phase must not advance to PhaseConfirmed, and Legacy state must NOT be deleted.
	status, err := f.handover.Status("acme")
	if err != nil {
		t.Fatal(err)
	}
	if status.Phase != PhaseFlipped {
		t.Fatalf("status.Phase = %q, want %q", status.Phase, PhaseFlipped)
	}
	if _, ok, err := f.legacyDB.GetRaw("acme"); err != nil || !ok {
		t.Fatalf("legacy state was deleted despite missing target state: ok=%v err=%v", ok, err)
	}
}
