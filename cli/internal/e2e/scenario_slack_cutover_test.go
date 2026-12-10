package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/pool"
)

// seedLegacySlackState writes realistic pre-migration Slack state directly into core's orgs.db,
// sealed under the OLD CONTEXT_DROP_TOKEN_KEY (exactly as production orgs look before cutover).
func seedLegacySlackState(t *testing.T, coreDBPath, oldKeyStr, org string, stateDoc map[string]any, teamID string, botAppIDs ...string) {
	t.Helper()
	d, err := db.Open(coreDBPath)
	if err != nil {
		t.Fatalf("open core db for seeding %s: %v", org, err)
	}
	defer d.Close()

	raw, err := json.Marshal(stateDoc)
	if err != nil {
		t.Fatalf("marshal slack state for %s: %v", org, err)
	}
	if _, err := d.Exec(
		`INSERT INTO extension_state (name, org, data) VALUES (?, ?, ?) ON CONFLICT (name, org) DO UPDATE SET data = excluded.data`,
		slack.Name, org, string(raw),
	); err != nil {
		t.Fatalf("insert extension_state for %s: %v", org, err)
	}
	if teamID != "" {
		if _, err := d.Exec(
			`INSERT INTO extension_keys (name, key, org) VALUES (?, ?, ?) ON CONFLICT (name, key) DO UPDATE SET org = excluded.org`,
			slack.Name, teamID, org,
		); err != nil {
			t.Fatalf("insert team claim for %s: %v", org, err)
		}
	}
	for _, appID := range botAppIDs {
		if _, err := d.Exec(
			`INSERT INTO extension_keys (name, key, org) VALUES (?, ?, ?) ON CONFLICT (name, key) DO UPDATE SET org = excluded.org`,
			"slack-app", appID, org,
		); err != nil {
			t.Fatalf("insert bot app claim %s for %s: %v", appID, org, err)
		}
	}
}

func runScenarioSlackCutover(t *testing.T, s *e2eStack) {
	trace := newTraceRecorder(
		"slack-cutover",
		"Zero-interruption per-org Slack cutover across real context-drop-server and context-drop-slack binaries with concurrent events, duplicate event_id replays, per-agent and persistent-agent bots, in-flight legacy OAuth, rollback, un-migrated side-by-side org, and shared-app rejection.",
		[]string{"cdrop", "context-drop-server", "context-drop-slack", "fake-slack-api", "fake-agents-worker"},
	)

	owner := s.signInOwner(t, logintest.Person{ID: "404", Email: "maya@slack.test", Name: "Maya", Verified: true})

	// Create 4 orgs:
	// 1. slack-acme: own Slack app + per-agent bot + persistent agent bot -> stage -> flip -> confirm(purge_legacy=true)
	// 2. slack-rollback: own Slack app -> stage -> flip -> mutate -> rollback -> verify preserved post-flip route
	// 3. slack-beta: own Slack app -> stays un-migrated side-by-side on legacy path
	// 4. slack-shared: retiring shared Slack app (App == nil, Install.AppID == "") -> refused by handover, stays on legacy
	acmeClient, acmeLocal := s.joinMachine(t, owner.createOrgAndMachineInvite("slack-acme"), "mac-acme", "cc-ac0e1111", "cc-ac0e2222")
	rbClient, rbLocal := s.joinMachine(t, owner.createOrgAndMachineInvite("slack-rollback"), "mac-rb", "cc-0b111111")
	betaClient, betaLocal := s.joinMachine(t, owner.createOrgAndMachineInvite("slack-beta"), "mac-beta", "cc-be0a1111")
	sharedClient, sharedLocal := s.joinMachine(t, owner.createOrgAndMachineInvite("slack-shared"), "mac-shared", "cc-500d1111")

	// Create a real persistent agent ("ops" -> machine "agent-ops") in slack-acme via the console API.
	if st, body := owner.api(http.MethodPost, "agents?org=slack-acme", map[string]any{
		"name":   "ops",
		"prompt": "Handle operations questions on Slack.",
	}, nil); st != http.StatusOK && st != http.StatusCreated {
		t.Fatalf("create persistent agent ops in slack-acme: status=%d body=%s", st, body)
	}

	oldSealer, err := slack.NewKeyRing(testOldTokenKey)
	if err != nil {
		t.Fatal(err)
	}
	sealOld := func(plain string) string {
		t.Helper()
		ct, err := oldSealer.Seal(plain)
		if err != nil {
			t.Fatal(err)
		}
		return ct
	}
	nowRFC := time.Now().UTC().Format(time.RFC3339Nano)

	// Seed slack-acme with realistic production state under OLD CONTEXT_DROP_TOKEN_KEY:
	// org own app, workspace install, bot config refresh token, per-agent session bot (A_BOT_DEV),
	// persistent agent bot (A_BOT_OPS), linked member Alex.
	seedLegacySlackState(t, s.coreDB, testOldTokenKey, "slack-acme", map[string]any{
		"app": map[string]any{
			"app_id": "A_ACME", "name": "Acme Agents", "client_id": "cid-acme",
			"client_secret_sealed":  sealOld("csec-acme"),
			"signing_secret_sealed": sealOld("ssec-acme"),
			"created_by":            "mac-acme", "created_at": nowRFC,
		},
		"installs": []any{
			map[string]any{
				"org": "slack-acme", "team_id": "T_ACME", "team_name": "Acme",
				"bot_user_id": "U0BOT_ACME", "app_id": "A_ACME",
				"token_sealed":          sealOld("xoxb-acme-tok"),
				"signing_secret_sealed": sealOld("ssec-acme"),
				"installed_by":          "mac-acme", "installed_at": nowRFC,
			},
		},
		"bot_config": map[string]any{
			"token_sealed":   sealOld("xoxe.xoxp-acme-cfg"),
			"refresh_sealed": sealOld("xoxe-acme-refresh"),
			"expires":        time.Now().Add(6 * time.Hour).UTC().Format(time.RFC3339Nano),
		},
		"bots": []any{
			map[string]any{
				"app_id": "A_BOT_DEV", "name": "DevBot", "agent": "mac-acme/cc-ac0e2222",
				"client_id": "bcid-dev", "client_secret_sealed": sealOld("bcsec-dev"),
				"signing_secret_sealed": sealOld("ssec-bot-dev"), "token_sealed": sealOld("xoxb-bot-dev"),
				"bot_user_id": "U0BOT_DEV", "team_id": "T_ACME",
				"created_by": "mac-acme", "created_at": nowRFC,
			},
			map[string]any{
				"app_id": "A_BOT_OPS", "name": "OpsBot", "agent": "agent-ops",
				"client_id": "bcid-ops", "client_secret_sealed": sealOld("bcsec-ops"),
				"signing_secret_sealed": sealOld("ssec-bot-ops"), "token_sealed": sealOld("xoxb-bot-ops"),
				"bot_user_id": "U0BOT_OPS", "team_id": "T_ACME",
				"created_by": "mac-acme", "created_at": nowRFC,
			},
		},
		"members": []any{
			map[string]any{"org": "slack-acme", "user_id": "U0000ALX", "name": "Alex", "added_by": "mac-acme", "added_at": nowRFC},
		},
	}, "T_ACME", "A_BOT_DEV", "A_BOT_OPS")

	// Seed slack-rollback, slack-beta (own apps), and slack-shared (retiring shared app: AppID == "").
	seedLegacySlackState(t, s.coreDB, testOldTokenKey, "slack-rollback", map[string]any{
		"app": map[string]any{
			"app_id": "A_RB", "name": "Rollback App", "client_id": "cid-rb",
			"client_secret_sealed": sealOld("csec-rb"), "signing_secret_sealed": sealOld("ssec-rb"),
			"created_by": "mac-rb", "created_at": nowRFC,
		},
		"installs": []any{
			map[string]any{
				"org": "slack-rollback", "team_id": "T_RB", "team_name": "RollbackCo",
				"bot_user_id": "U0BOT_RB", "app_id": "A_RB",
				"token_sealed": sealOld("xoxb-rb-tok"), "signing_secret_sealed": sealOld("ssec-rb"),
				"installed_by": "mac-rb", "installed_at": nowRFC,
			},
		},
	}, "T_RB")

	seedLegacySlackState(t, s.coreDB, testOldTokenKey, "slack-beta", map[string]any{
		"app": map[string]any{
			"app_id": "A_BETA", "name": "Beta App", "client_id": "cid-beta",
			"client_secret_sealed": sealOld("csec-beta"), "signing_secret_sealed": sealOld("ssec-beta"),
			"created_by": "mac-beta", "created_at": nowRFC,
		},
		"installs": []any{
			map[string]any{
				"org": "slack-beta", "team_id": "T_BETA", "team_name": "BetaCo",
				"bot_user_id": "U0BOT_BETA", "app_id": "A_BETA",
				"token_sealed": sealOld("xoxb-beta-tok"), "signing_secret_sealed": sealOld("ssec-beta"),
				"installed_by": "mac-beta", "installed_at": nowRFC,
			},
		},
	}, "T_BETA")

	seedLegacySlackState(t, s.coreDB, testOldTokenKey, "slack-shared", map[string]any{
		"installs": []any{
			map[string]any{
				"org": "slack-shared", "team_id": "T_SHARED", "team_name": "SharedCo",
				"bot_user_id": "U0BOT_SHARED", "app_id": "",
				"token_sealed": sealOld("xoxb-shared-tok"),
				"installed_by": "mac-shared", "installed_at": nowRFC,
			},
		},
	}, "T_SHARED")

	// Open real pre-cutover thread + DM routes via `Send` on Legacy (before any handover).
	openThread := func(cl *cdropClient, agent, target, text string) (channel, ts string) {
		t.Helper()
		res, err := cl.poolClient.Send(context.Background(), pool.SendRequest{To: target, Text: text, Agent: agent})
		if err != nil || len(res.Results) == 0 {
			t.Fatalf("pre-cutover Send(%s, %s): res=%+v err=%v", cl.membership.Org, target, res, err)
		}
		ch, threadTS, _ := strings.Cut(strings.TrimPrefix(res.Results[0].ID, "slack:"), "/")
		return ch, threadTS
	}
	acmeCh, acmeThread := openThread(acmeClient, "cc-ac0e1111", "#deploys", "acme pre-cutover thread")
	acmeDMCh, _ := openThread(acmeClient, "cc-ac0e1111", "@alex", "acme pre-cutover DM")
	rbCh, rbThread := openThread(rbClient, "cc-0b111111", "#deploys", "rollback pre-cutover thread")
	betaCh, betaThread := openThread(betaClient, "cc-be0a1111", "#deploys", "beta pre-cutover thread")
	sharedCh, sharedThread := openThread(sharedClient, "cc-500d1111", "#deploys", "shared pre-cutover thread")

	// Mint an in-flight legacy OAuth user-connect state BEFORE flip (sealed under OLD key, no v2 prefix)
	// by calling POST /v1/slack-acme/slack/connect on legacy core!
	var connectResp struct {
		URL string `json:"url"`
	}
	if err := acmeClient.poolClient.Post(context.Background(), "slack/connect", struct{}{}, &connectResp); err != nil {
		t.Fatalf("pre-flip slack/connect: %v", err)
	}
	connectLinkURL, err := url.Parse(connectResp.URL)
	if err != nil || connectLinkURL.Query().Get("state") == "" {
		t.Fatalf("unexpected pre-flip connect URL: %q", connectResp.URL)
	}
	inFlightLegacyState := connectLinkURL.Query().Get("state")
	s.slack.mu.Lock()
	s.slack.oauthMap["code-link-sam"] = fakeSlackOAuth{TeamID: "T_ACME", UserID: "U0000SAM", UserName: "Sam"}
	s.slack.mu.Unlock()

	trace.record(TraceEvent{
		Phase: "seed", Actor: "fixture", Target: "context-drop-server(orgs.db)",
		Action: "seed_pre_cutover_orgs", Status: "ok",
		Summary: "Seeded 4 orgs sealed under OLD CONTEXT_DROP_TOKEN_KEY: slack-acme (app + 2 bots + persistent agent + thread/DM routes + in-flight OAuth), slack-rollback, slack-beta, slack-shared",
	})

	// Helper to send a signed Slack event to the canonical /v1/slack/* URLs on context-drop-server.
	var evTSCounter atomic.Int64
	evTSCounter.Store(1700001000)
	postSlackEvent := func(path, signingSecret string, payload map[string]any) int {
		raw, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, s.coreURL+path, bytes.NewReader(raw))
		for k, vs := range slack.Sign(signingSecret, raw, time.Now()) {
			req.Header[k] = vs
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("POST %s: %v", path, err)
			return 0
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	makeThreadEvent := func(teamID, evID, ch, threadTS, text string) map[string]any {
		ts := strconv.FormatInt(evTSCounter.Add(1), 10) + ".000200"
		return map[string]any{
			"type": "event_callback", "team_id": teamID, "event_id": evID,
			"event": map[string]any{
				"type": "message", "user": "U0000ALX", "text": text,
				"channel": ch, "channel_type": "channel", "ts": ts, "thread_ts": threadTS,
			},
		}
	}
	makeDMEvent := func(teamID, evID, dmCh, text string) map[string]any {
		ts := strconv.FormatInt(evTSCounter.Add(1), 10) + ".000300"
		return map[string]any{
			"type": "event_callback", "team_id": teamID, "event_id": evID,
			"event": map[string]any{
				"type": "message", "user": "U0000ALX", "text": text,
				"channel": dmCh, "channel_type": "im", "ts": ts,
			},
		}
	}
	makeBotMentionEvent := func(teamID, appID, botUserID, evID, ch, text string) map[string]any {
		ts := strconv.FormatInt(evTSCounter.Add(1), 10) + ".000400"
		return map[string]any{
			"type": "event_callback", "team_id": teamID, "api_app_id": appID, "event_id": evID,
			"event": map[string]any{
				"type": "app_mention", "user": "U0000ALX", "text": "<@" + botUserID + "> " + text,
				"channel": ch, "channel_type": "channel", "ts": ts,
			},
		}
	}

	// 1. Shared-app org MUST be refused by Stage and Flip and stay on legacy!
	if st, body := s.adminDo(t, http.MethodPost, "/v1/admin/slack/handover/slack-shared/stage", map[string]any{}, nil); st != http.StatusConflict || !strings.Contains(string(body), "shared_app") {
		t.Fatalf("Stage(slack-shared) = %d %s, want 409 shared_app", st, body)
	}
	if st, body := s.adminDo(t, http.MethodPost, "/v1/admin/slack/handover/slack-shared/flip", map[string]any{}, nil); st != http.StatusConflict || !strings.Contains(string(body), "shared_app") {
		t.Fatalf("Flip(slack-shared) = %d %s, want 409 shared_app", st, body)
	}
	if st := postSlackEvent("/v1/slack/events", testSharedSlackSS, makeThreadEvent("T_SHARED", "EvShared-1", sharedCh, sharedThread, "shared-legacy-msg-1")); st != http.StatusOK {
		t.Fatalf("POST /v1/slack/events (shared) = %d", st)
	}
	poll(t, 5*time.Second, "shared-org receives legacy event", func() bool {
		for _, m := range sharedLocal.deliveries() {
			if strings.Contains(m.Text, "shared-legacy-msg-1") {
				return true
			}
		}
		return false
	})
	trace.record(TraceEvent{
		Phase: "guard", Actor: "operator", Target: "context-drop-server(/v1/admin/slack/handover/slack-shared)",
		Action: "reject_shared_app_cutover", Method: "POST", Path: "/v1/admin/slack/handover/slack-shared/stage", Status: "409",
		Summary: "Retiring shared-app org refused by handover (409 shared_app) and kept on legacy POST /v1/slack/events",
	})

	// 2. Track every unique event produced for slack-acme so we can prove ZERO drops and ZERO duplicates!
	var (
		expectedAcmeAgent = []string{} // unique tokens expected on mac-acme/cc-ac0e1111
		expectedAcmeOps   = []string{} // unique tokens expected on persistent agent-ops
		sentPayloadsMu    sync.Mutex
		sentPayloads      []struct {
			path    string
			secret  string
			payload map[string]any
		}
	)
	fireAndRecord := func(path, secret string, payload map[string]any, token string, isOps bool) {
		if st := postSlackEvent(path, secret, payload); st != http.StatusOK {
			t.Errorf("event %s on %s returned HTTP %d", token, path, st)
		}
		sentPayloadsMu.Lock()
		sentPayloads = append(sentPayloads, struct {
			path    string
			secret  string
			payload map[string]any
		}{path: path, secret: secret, payload: payload})
		if isOps {
			expectedAcmeOps = append(expectedAcmeOps, token)
		} else {
			expectedAcmeAgent = append(expectedAcmeAgent, token)
		}
		sentPayloadsMu.Unlock()
	}

	// Pre-stage events across org thread, org DM (routed to front-desk ops with DM route hint), per-agent bot, and persistent-agent bot.
	fireAndRecord("/v1/slack/events/slack-acme", "ssec-acme", makeThreadEvent("T_ACME", "EvAcme-Pre-Thread", acmeCh, acmeThread, "TOK-PRE-THREAD"), "TOK-PRE-THREAD", false)
	fireAndRecord("/v1/slack/events/slack-acme", "ssec-acme", makeDMEvent("T_ACME", "EvAcme-Pre-DM", acmeDMCh, "TOK-PRE-DM"), "TOK-PRE-DM", true)
	fireAndRecord("/v1/slack/bots/events/A_BOT_DEV", "ssec-bot-dev", makeBotMentionEvent("T_ACME", "A_BOT_DEV", "U0BOT_DEV", "EvAcme-Pre-DevBot", acmeCh, "TOK-PRE-DEVBOT"), "TOK-PRE-DEVBOT", false)
	fireAndRecord("/v1/slack/bots/events/A_BOT_OPS", "ssec-bot-ops", makeBotMentionEvent("T_ACME", "A_BOT_OPS", "U0BOT_OPS", "EvAcme-Pre-OpsBot", acmeCh, "TOK-PRE-OPSBOT"), "TOK-PRE-OPSBOT", true)

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("acme deliveries=%+v", acmeLocal.deliveries())
			t.Logf("worker turns=%+v", s.worker.snapshotTurns())
			t.Logf("slack posted=%+v", s.slack.postedMessages())
		}
	})

	poll(t, 5*time.Second, "pre-stage acme deliveries", func() bool {
		return len(acmeLocal.deliveries()) >= 2 && len(s.worker.snapshotTurns()) >= 2
	})

	// 3. STAGE slack-acme: copies + re-seals secrets under NEW key while Legacy still serves live traffic!
	var stageRec slack.HandoverRecord
	if st, body := s.adminDo(t, http.MethodPost, "/v1/admin/slack/handover/slack-acme/stage", map[string]any{"reseal": true}, &stageRec); st != http.StatusOK {
		t.Fatalf("Stage(slack-acme) = %d %s", st, body)
	}
	if stageRec.Phase != slack.PhaseCopying || stageRec.ResealedSecrets == 0 || stageRec.VerifiedSecrets < 9 {
		t.Fatalf("unexpected Stage(slack-acme) record: %+v", stageRec)
	}
	trace.record(TraceEvent{
		Phase: "stage", Actor: "operator", Target: "context-drop-server -> context-drop-slack",
		Action: "handover_stage", Method: "POST", Path: "/v1/admin/slack/handover/slack-acme/stage", Status: "200",
		Summary: fmt.Sprintf("Staged slack-acme (phase=copying, verified=%d, resealed=%d under new CONTEXT_DROP_SLACK_TOKEN_KEY)", stageRec.VerifiedSecrets, stageRec.ResealedSecrets),
		Detail:  map[string]any{"phase": stageRec.Phase, "verified_secrets": stageRec.VerifiedSecrets, "resealed_secrets": stageRec.ResealedSecrets},
	})

	// Open a NEW thread during PhaseCopying so final delta sync during Flip must capture it!
	deltaCh, deltaThread := openThread(acmeClient, "cc-ac0e1111", "#general", "acme opened during copying")

	// 4. Continuous live producer firing fresh events + duplicate event_id replays across the atomic FLIP!
	const burstCount = 16
	burstStarted := make(chan struct{})
	burstDone := make(chan struct{})
	go func() {
		defer close(burstDone)
		var wg sync.WaitGroup
		for i := range burstCount {
			evID := fmt.Sprintf("EvAcme-Burst-%02d", i)
			tok := fmt.Sprintf("TOK-BURST-%02d", i)
			var path, secret string
			var payload map[string]any
			isOps := false
			switch i % 4 {
			case 0:
				path, secret = "/v1/slack/events/slack-acme", "ssec-acme"
				payload = makeThreadEvent("T_ACME", evID, acmeCh, acmeThread, tok)
			case 1:
				path, secret = "/v1/slack/events/slack-acme", "ssec-acme"
				payload = makeDMEvent("T_ACME", evID, acmeDMCh, tok)
				isOps = true
			case 2:
				path, secret = "/v1/slack/bots/events/A_BOT_DEV", "ssec-bot-dev"
				payload = makeBotMentionEvent("T_ACME", "A_BOT_DEV", "U0BOT_DEV", evID, acmeCh, tok)
			case 3:
				path, secret = "/v1/slack/bots/events/A_BOT_OPS", "ssec-bot-ops"
				payload = makeBotMentionEvent("T_ACME", "A_BOT_OPS", "U0BOT_OPS", evID, acmeCh, tok)
				isOps = true
			}
			if i == 4 {
				close(burstStarted) // signal main goroutine to execute Flip right in the middle of traffic!
			}
			wg.Add(1)
			go func(p, sec string, pl map[string]any, tk string, ops bool) {
				defer wg.Done()
				fireAndRecord(p, sec, pl, tk, ops)
				// Immediate duplicate replay of the same event_id (often crosses the flip boundary!).
				if st := postSlackEvent(p, sec, pl); st != http.StatusOK {
					t.Errorf("duplicate replay %s returned %d", tk, st)
				}
			}(path, secret, payload, tok, isOps)
		}
		wg.Wait()
	}()

	<-burstStarted
	var flipRec slack.HandoverRecord
	if st, body := s.adminDo(t, http.MethodPost, "/v1/admin/slack/handover/slack-acme/flip", map[string]any{"reseal": true}, &flipRec); st != http.StatusOK {
		t.Fatalf("Flip(slack-acme) = %d %s", st, body)
	}
	if flipRec.Phase != slack.PhaseFlipped {
		t.Fatalf("expected phase=flipped, got %+v", flipRec)
	}
	trace.record(TraceEvent{
		Phase: "flip", Actor: "operator", Target: "context-drop-server -> context-drop-slack",
		Action: "handover_flip", Method: "POST", Path: "/v1/admin/slack/handover/slack-acme/flip", Status: "200",
		Summary: "Atomically flipped slack-acme under live traffic (delta-synced routes + recent event_ids)",
		Detail:  map[string]any{"phase": flipRec.Phase, "verified_hash": flipRec.VerifiedHash},
	})
	<-burstDone

	// Replay pre-stage event_ids AFTER flip -> MUST be deduped via synced slack_once (zero duplicates)!
	sentPayloadsMu.Lock()
	replays := append([]struct {
		path    string
		secret  string
		payload map[string]any
	}(nil), sentPayloads[:4]...)
	sentPayloadsMu.Unlock()
	for _, rp := range replays {
		if st := postSlackEvent(rp.path, rp.secret, rp.payload); st != http.StatusOK {
			t.Fatalf("post-flip replay of pre-flip event on %s returned %d", rp.path, st)
		}
	}
	trace.record(TraceEvent{
		Phase: "dedupe", Actor: "slack-producer", Target: "context-drop-server -> context-drop-slack",
		Action: "replay_pre_flip_event_ids", Status: "200",
		Summary: "Replayed 4 pre-flip event_ids after cutover; all accepted 200 OK and deduplicated via synced slack_once",
	})

	// Send event on the delta-synced thread opened during PhaseCopying -> must deliver via standalone context-drop-slack!
	fireAndRecord("/v1/slack/events/slack-acme", "ssec-acme", makeThreadEvent("T_ACME", "EvAcme-PostFlip-Delta", deltaCh, deltaThread, "TOK-POSTFLIP-DELTA"), "TOK-POSTFLIP-DELTA", false)

	// 5. Complete the PRE-FLIP in-flight OAuth link on /v1/slack/oauth AFTER flip (sealed under OLD key -> opened by context-drop-slack's KeyRing!).
	oauthResp, err := http.Get(s.coreURL + "/v1/slack/oauth?code=code-link-sam&state=" + url.QueryEscape(inFlightLegacyState))
	if err != nil {
		t.Fatalf("GET /v1/slack/oauth (in-flight legacy state): %v", err)
	}
	oauthBody, _ := io.ReadAll(oauthResp.Body)
	_ = oauthResp.Body.Close()
	if oauthResp.StatusCode != http.StatusOK || !strings.Contains(string(oauthBody), "Sam") {
		t.Fatalf("in-flight pre-flip /v1/slack/oauth failed after flip: status=%d body=%s", oauthResp.StatusCode, oauthBody)
	}
	trace.record(TraceEvent{
		Phase: "oauth", Actor: "user(Sam)", Target: "context-drop-server(/v1/slack/oauth) -> context-drop-slack",
		Action: "complete_inflight_legacy_oauth", Method: "GET", Path: "/v1/slack/oauth", Status: "200",
		Summary: "Pre-flip OAuth state sealed under OLD key completed seamlessly on context-drop-slack after flip",
	})

	// 6. CONFIRM slack-acme with purge_legacy=true -> verifies 0 legacy secrets, purges core legacy rows, blocks unforced rollback!
	var confirmOut struct {
		Record slack.HandoverRecord `json:"record"`
		Verify slack.VerifyResult   `json:"verify"`
	}
	if st, body := s.adminDo(t, http.MethodPost, "/v1/admin/slack/handover/slack-acme/confirm", map[string]any{"purge_legacy": true}, &confirmOut); st != http.StatusOK {
		t.Fatalf("Confirm(slack-acme) = %d %s", st, body)
	}
	if confirmOut.Record.Phase != slack.PhaseConfirmed || !confirmOut.Verify.Installed || confirmOut.Verify.LegacySecrets != 0 || confirmOut.Verify.Bots != 2 {
		t.Fatalf("unexpected Confirm(slack-acme): %+v", confirmOut)
	}
	if st, body := s.adminDo(t, http.MethodPost, "/v1/admin/slack/handover/slack-acme/rollback", map[string]any{"force": false}, nil); st != http.StatusConflict {
		t.Fatalf("unforced Rollback after Confirm = %d %s, want 409", st, body)
	}
	trace.record(TraceEvent{
		Phase: "confirm", Actor: "operator", Target: "context-drop-server -> context-drop-slack",
		Action: "handover_confirm", Method: "POST", Path: "/v1/admin/slack/handover/slack-acme/confirm", Status: "200",
		Summary: fmt.Sprintf("Confirmed slack-acme (phase=confirmed, legacy_secrets=0, bots=%d, purge_legacy=true)", confirmOut.Verify.Bots),
		Detail:  map[string]any{"bots": confirmOut.Verify.Bots, "routes": confirmOut.Verify.Routes, "members": confirmOut.Verify.Members, "verified_secrets": confirmOut.Verify.VerifiedSecrets},
	})

	// Post-confirm events AFTER legacy purge across org events, per-agent bot, AND persistent-agent bot!
	fireAndRecord("/v1/slack/events/slack-acme", "ssec-acme", makeThreadEvent("T_ACME", "EvAcme-PostConfirm-Thread", acmeCh, acmeThread, "TOK-POSTCONFIRM-THREAD"), "TOK-POSTCONFIRM-THREAD", false)
	fireAndRecord("/v1/slack/bots/events/A_BOT_DEV", "ssec-bot-dev", makeBotMentionEvent("T_ACME", "A_BOT_DEV", "U0BOT_DEV", "EvAcme-PostConfirm-DevBot", acmeCh, "TOK-POSTCONFIRM-DEVBOT"), "TOK-POSTCONFIRM-DEVBOT", false)
	fireAndRecord("/v1/slack/bots/events/A_BOT_OPS", "ssec-bot-ops", makeBotMentionEvent("T_ACME", "A_BOT_OPS", "U0BOT_OPS", "EvAcme-PostConfirm-OpsBot", acmeCh, "TOK-POSTCONFIRM-OPSBOT"), "TOK-POSTCONFIRM-OPSBOT", true)

	// 7. Replies still thread correctly via real `cdrop reply` and `cdrop slack status` works with ZERO reconnect!
	replyTarget := "slack:" + acmeCh + "/" + acmeThread
	if out, stderr, err := acmeClient.run("reply", replyTarget, "threaded reply after confirmed cutover"); err != nil {
		t.Fatalf("cdrop reply after cutover: %v\nout=%s stderr=%s", err, out, stderr)
	}
	statusOut, statusErr, err := acmeClient.run("slack", "status")
	if err != nil || !strings.Contains(statusOut, "Acme") {
		t.Fatalf("cdrop slack status after confirmed cutover: err=%v out=%q stderr=%q", err, statusOut, statusErr)
	}
	foundThreadedReply := false
	for _, pm := range s.slack.postedMessages() {
		if pm.Channel == acmeCh && pm.ThreadTS == acmeThread && strings.Contains(pm.Text, "threaded reply after confirmed cutover") && pm.Auth == "Bearer xoxb-acme-tok" {
			foundThreadedReply = true
			break
		}
	}
	if !foundThreadedReply {
		t.Fatalf("expected threaded reply posted to fakeSlackAPI on %s/%s with Acme token, got %+v", acmeCh, acmeThread, s.slack.postedMessages())
	}
	trace.record(TraceEvent{
		Phase: "verify-post-cutover", Actor: "cdrop(mac-acme)", Target: "context-drop-server -> context-drop-slack -> fake-slack-api",
		Action: "reply_and_status", Status: "ok",
		Summary: "Threaded reply posted to original thread_ts with Acme bot token and `cdrop slack status` succeeded with zero reconnect",
	})

	// 8. Assert ZERO dropped and ZERO duplicated deliveries for slack-acme!
	sentPayloadsMu.Lock()
	wantAgent := append([]string(nil), expectedAcmeAgent...)
	wantOps := append([]string(nil), expectedAcmeOps...)
	sentPayloadsMu.Unlock()

	poll(t, 15*time.Second, "all unique acme agent + ops deliveries", func() bool {
		return len(acmeLocal.deliveries()) >= len(wantAgent) && len(s.worker.snapshotTurns()) >= len(wantOps)
	})
	// Check exact delivery counts (every unique token delivered exactly once, total count exact).
	agentDeliveries := acmeLocal.deliveries()
	agentCounts := map[string]int{}
	for _, d := range agentDeliveries {
		for _, tok := range wantAgent {
			if strings.Contains(d.Text, tok) {
				agentCounts[tok]++
			}
		}
	}
	for _, tok := range wantAgent {
		if agentCounts[tok] != 1 {
			t.Errorf("agent delivery for %q = %d, want exactly 1 (zero drops, zero duplicates)", tok, agentCounts[tok])
		}
	}
	if len(agentDeliveries) != len(wantAgent) {
		t.Fatalf("total mac-acme deliveries = %d, want %d (duplicate or unexpected delivery)", len(agentDeliveries), len(wantAgent))
	}

	opsTurns := s.worker.snapshotTurns()
	opsCounts := map[string]int{}
	for _, tr := range opsTurns {
		for _, tok := range wantOps {
			if strings.Contains(tr.Text, tok) {
				opsCounts[tok]++
			}
		}
	}
	for _, tok := range wantOps {
		if opsCounts[tok] != 1 {
			t.Errorf("persistent agent-ops delivery for %q = %d, want exactly 1", tok, opsCounts[tok])
		}
	}
	// Verify every DM turn preserved the DM route hint to mac-acme/cc-ac0e1111 across cutover.
	dmRouteHintCount := 0
	for _, tr := range opsTurns {
		if strings.Contains(tr.Text, "channel: "+acmeDMCh) {
			if !strings.Contains(tr.Text, "mac-acme/cc-ac0e1111") {
				t.Errorf("DM turn lost DM route hint after cutover: %s", tr.Text)
			}
			dmRouteHintCount++
		}
	}
	if dmRouteHintCount < 5 {
		t.Fatalf("expected >=5 DM turns with preserved DM route hint, got %d", dmRouteHintCount)
	}
	if len(opsTurns) != len(wantOps) {
		t.Fatalf("total agent-ops turns = %d, want %d", len(opsTurns), len(wantOps))
	}
	trace.record(TraceEvent{
		Phase: "verify-invariants", Actor: "verifier", Target: "mac-acme + agent-ops",
		Action: "assert_exactly_once", Status: "ok",
		Summary: fmt.Sprintf("Exactly-once verified: %d/%d agent deliveries and %d/%d persistent-agent bot turns (0 dropped, 0 duplicated)", len(agentDeliveries), len(wantAgent), len(opsTurns), len(wantOps)),
		Detail:  map[string]any{"agent_deliveries": len(agentDeliveries), "persistent_turns": len(opsTurns), "dropped": 0, "duplicated": 0},
	})

	// 9. Un-migrated org (slack-beta) beside slack-acme is completely unaffected on the legacy path!
	if st := postSlackEvent("/v1/slack/events/slack-beta", "ssec-beta", makeThreadEvent("T_BETA", "EvBeta-AfterAcmeConfirm", betaCh, betaThread, "beta-unaffected-msg")); st != http.StatusOK {
		t.Fatalf("beta event after acme confirm = %d", st)
	}
	poll(t, 5*time.Second, "beta receives legacy event unaffected", func() bool {
		for _, m := range betaLocal.deliveries() {
			if strings.Contains(m.Text, "beta-unaffected-msg") {
				return true
			}
		}
		return false
	})
	if out, stderr, err := betaClient.run("reply", "slack:"+betaCh+"/"+betaThread, "beta legacy reply"); err != nil {
		t.Fatalf("beta reply: %v\nout=%s stderr=%s", err, out, stderr)
	}
	trace.record(TraceEvent{
		Phase: "side-by-side", Actor: "slack-beta", Target: "context-drop-server(legacy)",
		Action: "verify_unmigrated_org", Status: "ok",
		Summary: "Un-migrated org slack-beta continued receiving events and replying on legacy path unaffected",
	})

	// 10. Rollback run on slack-rollback: stage -> flip -> open new thread while flipped -> rollback -> verify post-flip route preserved + zero drops/dups!
	if st, body := s.adminDo(t, http.MethodPost, "/v1/admin/slack/handover/slack-rollback/stage", map[string]any{"reseal": true}, nil); st != http.StatusOK {
		t.Fatalf("Stage(slack-rollback) = %d %s", st, body)
	}
	if st, body := s.adminDo(t, http.MethodPost, "/v1/admin/slack/handover/slack-rollback/flip", map[string]any{"reseal": true}, nil); st != http.StatusOK {
		t.Fatalf("Flip(slack-rollback) = %d %s", st, body)
	}
	// Open a new thread while flipped (written to context-drop-slack's DB!).
	rbPostCh, rbPostThread := openThread(rbClient, "cc-0b111111", "#general", "opened while flipped on rollback org")
	if st := postSlackEvent("/v1/slack/events/slack-rollback", "ssec-rb", makeThreadEvent("T_RB", "EvRB-WhileFlipped", rbCh, rbThread, "RB-WHILE-FLIPPED")); st != http.StatusOK {
		t.Fatalf("RB event while flipped = %d", st)
	}
	poll(t, 5*time.Second, "rb receives while-flipped event", func() bool {
		for _, m := range rbLocal.deliveries() {
			if strings.Contains(m.Text, "RB-WHILE-FLIPPED") {
				return true
			}
		}
		return false
	})

	// Rollback slack-rollback back to legacy (re-seals secrets back to OLD key + syncs post-flip route & once IDs!).
	var rbRec slack.HandoverRecord
	if st, body := s.adminDo(t, http.MethodPost, "/v1/admin/slack/handover/slack-rollback/rollback", map[string]any{"force": false}, &rbRec); st != http.StatusOK || rbRec.Phase != slack.PhaseLegacy {
		t.Fatalf("Rollback(slack-rollback) = %d %s rec=%+v", st, body, rbRec)
	}
	// Replay EvRB-WhileFlipped after rollback -> must NOT duplicate (once synced back to legacy)!
	if st := postSlackEvent("/v1/slack/events/slack-rollback", "ssec-rb", makeThreadEvent("T_RB", "EvRB-WhileFlipped", rbCh, rbThread, "RB-WHILE-FLIPPED")); st != http.StatusOK {
		t.Fatalf("RB replay after rollback = %d", st)
	}
	// Send event on the thread that was created WHILE FLIPPED -> must deliver on Legacy after rollback!
	if st := postSlackEvent("/v1/slack/events/slack-rollback", "ssec-rb", makeThreadEvent("T_RB", "EvRB-AfterRollback-NewThread", rbPostCh, rbPostThread, "RB-POSTFLIP-ROUTE-SURVIVED")); st != http.StatusOK {
		t.Fatalf("RB post-rollback event = %d", st)
	}
	poll(t, 5*time.Second, "rb receives post-rollback event on post-flip route", func() bool {
		for _, m := range rbLocal.deliveries() {
			if strings.Contains(m.Text, "RB-POSTFLIP-ROUTE-SURVIVED") {
				return true
			}
		}
		return false
	})
	rbDelivs := rbLocal.deliveries()
	if len(rbDelivs) != 2 {
		t.Fatalf("expected exactly 2 deliveries on slack-rollback (1 while flipped + 1 after rollback, 0 duplicates), got %d: %+v", len(rbDelivs), rbDelivs)
	}
	trace.record(TraceEvent{
		Phase: "rollback", Actor: "operator", Target: "context-drop-server <-> context-drop-slack",
		Action: "handover_rollback", Method: "POST", Path: "/v1/admin/slack/handover/slack-rollback/rollback", Status: "200",
		Summary: "Rolled back slack-rollback to legacy; post-flip thread route and event dedupe preserved with secrets re-sealed back under OLD key",
	})

	trace.persist(t, "trace-slack-cutover.json")
}
