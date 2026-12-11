package slack_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensions/slack"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/pool"
)

// TestSlackStateFromBeforeExtensionsStillWorks opens an org file in the shape the server wrote before
// Slack became an extension, and checks Slack still knows the org's workspace and people.
func TestSlackStateFromBeforeExtensionsStillWorks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orgs.json")
	sealer, _ := orgserver.OpenStore(filepath.Join(t.TempDir(), "x.json"))
	sealer.SetSealKey("token-key")
	sealed, err := sealer.Seal("xoxb-old")
	if err != nil {
		t.Fatal(err)
	}
	old := map[string]any{
		"orgs":           []any{map[string]any{"id": "acme", "join_token_hash": "h"}},
		"machines":       []any{},
		"slack_installs": []any{map[string]any{"org": "acme", "team_id": "T1", "team_name": "Acme", "bot_user_id": "U0000BOT", "token_sealed": sealed}},
		"slack_members":  []any{map[string]any{"org": "acme", "user_id": "U0000ALX", "name": "Alex"}},
		"slack_routes":   []any{map[string]any{"org": "acme", "channel": "D1", "agents": []string{"laptop/cc-00000001"}, "at": time.Now()}},
	}
	raw, _ := json.Marshal(old)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := orgserver.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSealKey("token-key")
	ext := &slack.Ext{ClientID: "cid", ClientSecret: "cs", SigningSecret: "ss"}
	s := orgserver.New(store, "", nil)
	s.Extensions = append(s.Extensions, ext)
	s.Register(http.NewServeMux())
	if m, ok := ext.Member("acme", "U0000ALX"); !ok || m.Name != "Alex" {
		t.Fatalf("member %+v %v, want Alex carried over", m, ok)
	}
	if !store.HasOrg("acme") {
		t.Fatal("org lost")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("old file still in place: %v", err)
	}
	store.Close()
	again, err := orgserver.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	again.SetSealKey("token-key")
	ext2 := &slack.Ext{ClientID: "cid", ClientSecret: "cs", SigningSecret: "ss"}
	s2 := orgserver.New(again, "", nil)
	s2.Extensions = append(s2.Extensions, ext2)
	s2.Register(http.NewServeMux())
	if m, ok := ext2.Member("acme", "U0000ALX"); !ok || m.Name != "Alex" || len(again.Orgs()) != 1 {
		t.Fatalf("after restart: member %+v %v, orgs %v", m, ok, again.Orgs())
	}
}

// TestEachOrgsExtensionStateIsSavedApart checks that one org's change writes only its own row, and
// that a restart brings every org's state back.
func TestEachOrgsExtensionStateIsSavedApart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orgs.db")
	store, err := orgserver.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSealKey("k")
	for _, id := range []string{"acme", "beta"} {
		if _, err := store.CreateOrg(id); err != nil {
			t.Fatal(err)
		}
	}
	ext := &slack.Ext{ClientID: "cid", ClientSecret: "cs", SigningSecret: "ss"}
	s := orgserver.New(store, "", nil)
	s.Extensions = append(s.Extensions, ext)
	s.Register(http.NewServeMux())
	for i, id := range []string{"acme", "beta"} {
		if err := ext.Connect(slack.Workspace{Org: id, TeamID: "T" + id, TeamName: id}, "xoxb-"+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}
	rows := map[string]string{}
	if err := store.EachExtension("slack", func(org string, data json.RawMessage) error { rows[org] = string(data); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || strings.Contains(rows["acme"], "Tbeta") || strings.Contains(rows["beta"], "Tacme") {
		t.Fatalf("rows %v", rows)
	}
	store.Close()
	again, _ := orgserver.OpenStore(path)
	again.SetSealKey("k")
	ext2 := &slack.Ext{ClientID: "cid", ClientSecret: "cs", SigningSecret: "ss"}
	s2 := orgserver.New(again, "", nil)
	s2.Extensions = append(s2.Extensions, ext2)
	s2.Register(http.NewServeMux())
	if err := ext2.Connect(slack.Workspace{Org: "beta", TeamID: "Tacme", TeamName: "x"}, "xoxb-z"); err == nil {
		t.Fatal("after restart, beta took acme's workspace")
	}
}

// TestPreMoveBundledSlackStateUnchanged writes an extension_state + extension_keys row directly in the
// exact SQLite schema and JSON shape produced before the move (table extension_state, extension="slack",
// sealed with CONTEXT_DROP_TOKEN_KEY), then boots a server with the moved slack extension and verifies
// it unseals the token, serves status, and posts to Slack using that exact token.
func TestPreMoveBundledSlackStateUnchanged(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "orgs.db")
	const sealKey = "prod-token-key-fixture"

	store, err := orgserver.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSealKey(sealKey)
	token, err := store.CreateOrg("acme")
	if err != nil {
		t.Fatal(err)
	}
	sealedBotToken, err := store.Seal("xoxb-pre-move-token")
	if err != nil {
		t.Fatal(err)
	}
	// Exact pre-move JSON schema written by internal/extensions/slack into extension_state.
	fixtureJSON := map[string]any{
		"installs": []any{map[string]any{
			"org":          "acme",
			"team_id":      "T1",
			"team_name":    "Acme PreMove",
			"bot_user_id":  "U0000BOT",
			"token_sealed": sealedBotToken,
			"installed_by": "Ada",
		}},
		"members": []any{map[string]any{
			"org":     "acme",
			"user_id": "U0000ALX",
			"name":    "Alex",
		}},
	}
	rawFixture, _ := json.Marshal(fixtureJSON)
	if _, err := store.DB().Exec(`INSERT INTO extension_state (name, org, data) VALUES (?, ?, ?)`, "slack", "acme", string(rawFixture)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`INSERT INTO extension_keys (name, key, org) VALUES (?, ?, ?)`, "slack", "T1", "acme"); err != nil {
		t.Fatal(err)
	}
	store.Close()

	// Re-open the database with the moved extension and verify it serves and uses the pre-move state.
	fs := &fakeSlack{}
	api := httptest.NewServer(fs)
	t.Cleanup(api.Close)

	reopened, err := orgserver.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	reopened.SetSealKey(sealKey)

	ext := &slack.Ext{API: api.URL}
	s := orgserver.New(reopened, "", nil)
	s.Extensions = append(s.Extensions, ext)
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	m, err := pool.Join(context.Background(), nil, srv.URL, token, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	c := pool.Client{Membership: m}
	var st slack.Status
	if err := c.Post(context.Background(), "slack/status", struct{}{}, &st); err != nil {
		t.Fatal(err)
	}
	if !st.Installed || st.Team != "Acme PreMove" {
		t.Fatalf("status from pre-move state = %+v, want Installed=true Team=Acme PreMove", st)
	}
	if _, err := c.Send(context.Background(), pool.SendRequest{To: "#deploys", Text: "hello from moved ext"}); err != nil {
		t.Fatal(err)
	}
	auths := fs.auths("chat.postMessage")
	if len(auths) != 1 || auths[0] != "Bearer xoxb-pre-move-token" {
		t.Fatalf("Slack post auth = %v, want Bearer xoxb-pre-move-token", auths)
	}
}
