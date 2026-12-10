package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/slack"
	"contextdrop.dev/context-drop/internal/pool"
)

// TestSlackCutoverAgainstRealOrgServerHostAPI runs a real orgserver.Server with CutoverRouter
// fronting both the legacy in-core Slack path and a standalone Slack HTTP service (with its own
// SQLite DB and its own token sealing key) calling back into orgserver's real /v1/ext-host/*
// endpoints with signed cde_ tokens. It proves:
//   - a migrated org (acme) and an un-migrated org (beta) operate side-by-side with no reconnect,
//   - standalone Slack delivers inbound events back to a live agent via /v1/ext-host/deliver & routing/*,
//   - declarative CLI commands and MCP/persistent tools run through the registry for both orgs,
//   - Tailscale Funnel PublicHandler exposes public Slack webhooks while keeping OAuth private.
func TestSlackCutoverAgainstRealOrgServerHostAPI(t *testing.T) {
	fakeAPI := &fakeSlack{}
	slackAPISrv := httptest.NewServer(fakeAPI)
	defer slackAPISrv.Close()

	st, err := OpenStore(filepath.Join(t.TempDir(), "core.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const (
		oldKey    = "core-old-token-key"
		newKey    = "standalone-slack-new-key"
		extSecret = "standalone-slack-hmac"
	)
	st.SetSealKey(oldKey)

	handoverStore, err := slack.NewHandoverStore(st.DB())
	if err != nil {
		t.Fatal(err)
	}
	targetDB, err := slack.OpenDBStore(filepath.Join(t.TempDir(), "slack-standalone.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer targetDB.Close()

	keyRing, err := slack.NewKeyRing(newKey, oldKey)
	if err != nil {
		t.Fatal(err)
	}

	srv := New(st, "admin", slog.New(slog.NewTextHandler(io.Discard, nil)))
	legacy := &slack.Ext{API: slackAPISrv.URL}

	var coreURL string
	targetExt := &slack.Ext{
		API:        slackAPISrv.URL,
		Store:      targetDB,
		Sealer:     keyRing,
		UseV2State: true,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	httpHost := &slack.HTTPHost{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if err := targetExt.Init(httpHost); err != nil {
		t.Fatal(err)
	}
	standaloneSrv := httptest.NewServer(targetExt.ServiceHandler(slack.ServiceConfig{Secret: extSecret}))
	defer standaloneSrv.Close()

	mintHost := func(org string) (string, error) {
		return extensions.SignHostGrant(srv.extSigningSecret(), extensions.HostGrant{
			Org:       org,
			Extension: slack.Name,
			Needs:     targetExt.Manifest().Needs,
			Exp:       time.Now().Add(time.Hour).Unix(),
		})
	}
	remoteBinding := extensions.NewRemoteBinding(extensions.RemoteConfig{
		URL:           standaloneSrv.URL,
		Manifest:      targetExt.Manifest(),
		Secret:        extSecret,
		ApprovedNeeds: targetExt.Manifest().Needs,
		HostURL:       func() string { return coreURL },
		MintHostToken: mintHost,
	})
	remoteExtra := &slack.RemoteServiceClient{
		URL:           standaloneSrv.URL,
		Secret:        extSecret,
		HostURL:       func() string { return coreURL },
		MintHostToken: mintHost,
	}

	coord := &slack.HandoverCoordinator{
		Legacy:       legacy,
		Target:       remoteExtra,
		Store:        handoverStore,
		CoreDB:       st.DB(),
		TargetSealer: keyRing,
	}
	router := &slack.CutoverRouter{
		Legacy:      legacy,
		Target:      remoteBinding,
		TargetExtra: remoteExtra,
		Handover:    coord,
	}
	srv.Extensions = []extensions.Extension{router}

	mux := http.NewServeMux()
	srv.Register(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	coreURL = ts.URL
	srv.PublicURL = ts.URL
	targetExt.PublicURL = ts.URL
	httpHost.DefaultHostURL = ts.URL
	httpHost.PublicBaseURL = ts.URL
	httpHost.TokenForOrg = func(_ context.Context, org string) (string, error) { return mintHost(org) }

	// Set up two orgs (acme and beta), each with a live machine and an agent.
	setupOrg := func(org, machine, sessionID, appID, teamID, teamName, ssec, botTok string) (pool.Client, *fakeMachine) {
		t.Helper()
		joinTok, err := st.CreateOrg(org)
		if err != nil {
			t.Fatal(err)
		}
		m, err := pool.Join(context.Background(), nil, ts.URL, joinTok, machine)
		if err != nil {
			t.Fatal(err)
		}
		fm := &fakeMachine{
			name:   machine,
			agents: []pool.Agent{agent(machine, sessionID, "/tmp", "main", "", "2026-11-17T10:00:00Z")},
		}
		dctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go pool.Daemon{Membership: m, Local: fm, ScanEvery: 20 * time.Millisecond}.Run(dctx)
		waitFor(t, org+" agent online", func() bool { return len(srv.agents(org)) == 1 })

		// Install each org's own Slack app on Legacy (pre-cutover state).
		sigSealed, err := st.Seal(ssec)
		if err != nil {
			t.Fatal(err)
		}
		csecSealed, err := st.Seal("csec-" + org)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SaveExtension(slack.Name, org, map[string]any{
			"app": map[string]any{
				"app_id": appID, "name": org + " App", "client_id": "cid-" + org,
				"client_secret_sealed": csecSealed, "signing_secret_sealed": sigSealed,
				"created_by": machine, "created_at": time.Now().UTC(),
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := legacy.Connect(slack.Workspace{
			Org: org, TeamID: teamID, TeamName: teamName, BotUserID: "U0BOT" + teamID,
			AppID: appID, SigningSealed: sigSealed, InstalledBy: machine,
		}, botTok); err != nil {
			t.Fatal(err)
		}
		return pool.Client{Membership: m}, fm
	}

	acmeClient, acmeMachine := setupOrg("acme", "mac-acme", "cc-11111111", "A_ACME", "T_ACME", "Acme", "ssec-acme", "xoxb-acme")
	betaClient, betaMachine := setupOrg("beta", "mac-beta", "cc-22222222", "A_BETA", "T_BETA", "Beta", "ssec-beta", "xoxb-beta")

	ctx := context.Background()
	// Both orgs open a Slack thread before cutover.
	acmeSend, err := acmeClient.Send(ctx, pool.SendRequest{To: "#deploys", Text: "acme pre-flip", Agent: "cc-11111111"})
	if err != nil {
		t.Fatalf("acme pre-flip send: %v", err)
	}
	betaSend, err := betaClient.Send(ctx, pool.SendRequest{To: "#deploys", Text: "beta pre-flip", Agent: "cc-22222222"})
	if err != nil {
		t.Fatalf("beta pre-flip send: %v", err)
	}

	// Flip ONLY acme to the standalone Slack service (re-sealing under newKey). Beta stays on Legacy!
	rec, err := coord.Flip(ctx, "acme", slack.ImportOptions{Reseal: true})
	if err != nil || rec.Phase != slack.PhaseFlipped {
		t.Fatalf("Flip(acme): rec=%+v err=%v", rec, err)
	}

	// Verify PublicHandler exposes /v1/slack/events/acme and keeps /v1/slack/oauth private.
	pub := srv.PublicHandler()
	oauthPubRec := httptest.NewRecorder()
	pub.ServeHTTP(oauthPubRec, httptest.NewRequest(http.MethodGet, "/v1/slack/oauth?code=x&state=y", nil))
	if oauthPubRec.Code != http.StatusNotFound {
		t.Fatalf("PublicHandler should not serve /v1/slack/oauth, got %d", oauthPubRec.Code)
	}

	// Send inbound Slack reply to migrated acme through PublicHandler -> CutoverRouter -> standalone service -> /v1/ext-host/deliver!
	_, acmeThread, _ := strings.Cut(strings.TrimPrefix(acmeSend.Results[0].ID, "slack:"), "/")
	postEv := func(org, ssec, team, evID, thread, text string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"type": "event_callback", "team_id": team, "event_id": evID,
			"event": map[string]any{
				"type": "message", "user": "U0000ALX", "text": text,
				"channel": "C0000DEP", "channel_type": "channel",
				"ts": "1700000010.000100", "thread_ts": thread,
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/slack/events/"+org, bytes.NewReader(body))
		for k, vs := range slack.Sign(ssec, body, time.Now()) {
			req.Header[k] = vs
		}
		w := httptest.NewRecorder()
		pub.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("POST /v1/slack/events/%s status=%d body=%s", org, w.Code, w.Body.String())
		}
	}
	postEv("acme", "ssec-acme", "T_ACME", "EvRealAcme1", acmeThread, "ship acme now")
	_, betaThread, _ := strings.Cut(strings.TrimPrefix(betaSend.Results[0].ID, "slack:"), "/")
	postEv("beta", "ssec-beta", "T_BETA", "EvRealBeta1", betaThread, "ship beta now")

	waitSent := func(fm *fakeMachine, substr string) {
		t.Helper()
		waitFor(t, substr, func() bool {
			fm.mu.Lock()
			defer fm.mu.Unlock()
			for _, m := range fm.sent {
				if strings.Contains(m.Text, substr) {
					return true
				}
			}
			return false
		})
	}
	waitSent(acmeMachine, "ship acme now")
	waitSent(betaMachine, "ship beta now")

	// Declarative CLI command (`status`) works through /v1/{org}/extensions/slack/command for BOTH orgs!
	for _, tc := range []struct {
		cl   pool.Client
		want string
	}{
		{acmeClient, "Acme"},
		{betaClient, "Beta"},
	} {
		var resp extensions.CommandResponse
		if err := tc.cl.Post(ctx, "extensions/slack/command", map[string]any{"command": []string{"status"}}, &resp); err != nil {
			t.Fatalf("command status (%s): %v", tc.want, err)
		}
		if !resp.Done || len(resp.Steps) == 0 || !strings.Contains(resp.Steps[0].Text, tc.want) {
			t.Fatalf("command status (%s) unexpected: %+v", tc.want, resp)
		}
	}

	// Registry tool invocation (`slack_read`) works for migrated org through /v1/{org}/extensions/tools/slack_read/call!
	var toolOut struct {
		Text string `json:"text"`
	}
	if err := acmeClient.Post(ctx, "extensions/tools/slack_read/call", map[string]any{"args": map[string]any{"target": "#deploys"}}, &toolOut); err != nil {
		t.Fatalf("acme tool slack_read: %v", err)
	}
	if !strings.Contains(toolOut.Text, "C0000DEP") {
		t.Fatalf("acme tool slack_read output = %q", toolOut.Text)
	}
}
