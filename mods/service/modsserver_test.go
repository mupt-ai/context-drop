package modsserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods"
	"contextdrop.dev/context-drop/server/db"
)

func openTestDB(t *testing.T, name string) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestRemoteHTTPClientAndServiceAuth(t *testing.T) {
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}
	rt, err := NewRuntime("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	store, err := OpenStore(openTestDB(t, "mods.db"))
	if err != nil {
		t.Fatal(err)
	}
	const secret = "s2s-shared-secret"
	svc := NewService(store, rt, "", "", secret, nil)
	svc.Timeout = 20 * time.Second
	srv := httptest.NewServer(NewHandler(svc, nil))
	t.Cleanup(srv.Close)
	svc.KVBase = srv.URL

	// Health endpoints are unauthenticated.
	for _, path := range []string{"/health", "/healthz"} {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, res.StatusCode)
		}
	}

	// Wrong or missing X-Mods-Secret is rejected.
	badClient := &mods.HTTPClient{BaseURL: srv.URL, Secret: "wrong"}
	if _, err := badClient.List(t.Context(), "acme"); err == nil {
		t.Fatal("request with wrong secret succeeded")
	}

	client := &mods.HTTPClient{BaseURL: srv.URL, Secret: secret, Timeout: 20 * time.Second}
	src := `import { mod, z } from "@contextdrop/mod"
export default mod({
  name: "kvcount",
  description: "Counts in direct KV",
  input: z.object({ step: z.number().default(1) }),
  can: ["kv"],
  async run({ step }, cd) {
    const cur = Number((await cd.kv.get("n")) ?? 0)
    await cd.kv.set("n", cur + step)
    return cur + step
  },
})`
	meta, err := client.Describe(t.Context(), src, mods.CoreCapabilities)
	if err != nil || meta.Name != "kvcount" {
		t.Fatalf("Describe = %+v, %v", meta, err)
	}
	sum, err := client.Put(t.Context(), "acme", "laptop", src, meta)
	if err != nil || sum.Name != "kvcount" || sum.Author != "laptop" {
		t.Fatalf("Put = %+v, %v", sum, err)
	}
	list, err := client.List(t.Context(), "acme")
	if err != nil || len(list) != 1 || list[0].Name != "kvcount" {
		t.Fatalf("List = %+v, %v", list, err)
	}
	gotMod, gotSrc, err := client.Get(t.Context(), "acme", "kvcount")
	if err != nil || gotMod.Name != "kvcount" || gotSrc != src {
		t.Fatalf("Get = %+v, %q, %v", gotMod, gotSrc, err)
	}

	// Call executes Deno and persists KV directly to modsserver (not orgserver).
	out, err := client.Call(t.Context(), "acme", "kvcount", json.RawMessage(`{"step":2}`), mods.Caller{Kind: "machine", Machine: "laptop"}, 0)
	if err != nil || string(out) != "2" {
		t.Fatalf("first Call = %s, %v", out, err)
	}
	out, err = client.Call(t.Context(), "acme", "kvcount", json.RawMessage(`{"step":3}`), mods.Caller{Kind: "machine", Machine: "laptop"}, 0)
	if err != nil || string(out) != "5" {
		t.Fatalf("second Call = %s, %v", out, err)
	}

	// Details and History reflect usage and versions.
	details, err := client.Details(t.Context(), "acme")
	if err != nil || len(details) != 1 || details[0].Calls != 2 || details[0].Failed != 0 {
		t.Fatalf("Details = %+v, %v", details, err)
	}
	hist, err := client.History(t.Context(), "acme", "kvcount")
	if err != nil || len(hist.Versions) != 1 || hist.Calls != 2 {
		t.Fatalf("History = %+v, %v", hist, err)
	}

	// Delete removes the mod; deleting again returns not_found.
	if err := client.Delete(t.Context(), "acme", "kvcount"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	var me *mods.Error
	if err := client.Delete(t.Context(), "acme", "kvcount"); !errors.As(err, &me) || me.Code != "not_found" {
		t.Fatalf("second Delete = %v, want not_found", err)
	}

	// DeleteOrg is idempotent even when called twice on an org with or without mods.
	if _, err := client.Put(t.Context(), "acme", "laptop", src, meta); err != nil {
		t.Fatal(err)
	}
	if err := client.DeleteOrg(t.Context(), "acme"); err != nil {
		t.Fatalf("first DeleteOrg: %v", err)
	}
	if err := client.DeleteOrg(t.Context(), "acme"); err != nil {
		t.Fatalf("second DeleteOrg: %v", err)
	}
	if list, err := client.List(t.Context(), "acme"); err != nil || len(list) != 0 {
		t.Fatalf("List after DeleteOrg = %+v, %v", list, err)
	}
}

func TestHTTPClientCloudRunIAMAuth(t *testing.T) {
	var metaCalls atomic.Int32
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing metadata flavor", http.StatusForbidden)
			return
		}
		if r.URL.Query().Get("audience") == "" {
			http.Error(w, "missing audience", http.StatusBadRequest)
			return
		}
		metaCalls.Add(1)
		_, _ = w.Write([]byte("fake-google-id-token"))
	}))
	t.Cleanup(metaSrv.Close)

	var gotSecret, gotAuth string
	modsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSecret = r.Header.Get(mods.SecretHeader)
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(modsSrv.Close)

	on := true
	client := &mods.HTTPClient{
		BaseURL:     modsSrv.URL,
		Secret:      "shared-secret",
		IAMAuth:     &on,
		MetadataURL: metaSrv.URL,
	}
	for range 2 {
		if _, err := client.List(t.Context(), "acme"); err != nil {
			t.Fatalf("List with IAM auth: %v", err)
		}
	}
	if gotSecret != "shared-secret" {
		t.Fatalf("X-Mods-Secret = %q, want shared-secret", gotSecret)
	}
	if gotAuth != "Bearer fake-google-id-token" {
		t.Fatalf("Authorization = %q, want Bearer fake-google-id-token", gotAuth)
	}
	if metaCalls.Load() != 1 {
		t.Fatalf("metadata server called %d times, want 1 (token cached)", metaCalls.Load())
	}
}

func TestDirectKVEnforcesSignedTokenAndCapability(t *testing.T) {
	store, err := OpenStore(openTestDB(t, "kv.db"))
	if err != nil {
		t.Fatal(err)
	}
	const secret = "kv-secret"
	svc := NewService(store, nil, "", "", secret, nil)
	h := NewHandler(svc, nil)

	if _, err := store.Put("acme", mods.Meta{Name: "lock", Can: []string{"kv"}}, "src", "laptop"); err != nil {
		t.Fatal(err)
	}

	postKV := func(org, auth string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/"+org+"/kv", strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Valid token for a live call with kv capability succeeds.
	const liveCallID = "call-live-1"
	svc.registerCall(liveCallID, liveCall{cancel: func() {}, expires: time.Now().Add(time.Minute)})
	goodTok, err := mods.SignGrant(secret, mods.Grant{CallID: liveCallID, InstanceID: svc.InstanceID, Org: "acme", Mod: "lock", Can: map[string]bool{"kv": true}}, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if rec := postKV("acme", goodTok, `{"op":"set","key":"k","value":"v"}`); rec.Code != http.StatusOK {
		t.Fatalf("valid kv set = %d %s", rec.Code, rec.Body)
	}

	// Wrong org in URL is rejected.
	if rec := postKV("other", goodTok, `{"op":"get","key":"k"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("cross-org kv = %d, want 401", rec.Code)
	}

	// Token lacking kv capability is rejected with 403.
	noKVTok, _ := mods.SignGrant(secret, mods.Grant{CallID: liveCallID, InstanceID: svc.InstanceID, Org: "acme", Mod: "lock", Can: map[string]bool{"list": true}}, time.Now().Add(time.Minute))
	if rec := postKV("acme", noKVTok, `{"op":"get","key":"k"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("kv without capability = %d, want 403", rec.Code)
	}

	// Expired token is rejected with 401.
	expTok, _ := mods.SignGrant(secret, mods.Grant{CallID: liveCallID, InstanceID: svc.InstanceID, Org: "acme", Mod: "lock", Can: map[string]bool{"kv": true}}, time.Now().Add(-time.Second))
	if rec := postKV("acme", expTok, `{"op":"get","key":"k"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired kv token = %d, want 401", rec.Code)
	}

	// Redeploying the mod without "kv" revokes KV access immediately for an in-flight call.
	if _, err := store.Put("acme", mods.Meta{Name: "lock", Can: []string{"list"}}, "src2", "laptop"); err != nil {
		t.Fatal(err)
	}
	if rec := postKV("acme", goodTok, `{"op":"get","key":"k"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("kv after redeploy dropping kv = %d, want 403", rec.Code)
	}

	// Deleting the mod revokes KV access immediately for an in-flight call.
	if err := store.Delete("acme", "lock"); err != nil {
		t.Fatal(err)
	}
	if rec := postKV("acme", goodTok, `{"op":"get","key":"k"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("kv after mod delete = %d, want 401", rec.Code)
	}

	// Ending the call revokes KV access even if the mod is re-created with kv.
	if _, err := store.Put("acme", mods.Meta{Name: "lock", Can: []string{"kv"}}, "src3", "laptop"); err != nil {
		t.Fatal(err)
	}
	svc.endCall(liveCallID)
	svc.wg.Done()
	if rec := postKV("acme", goodTok, `{"op":"get","key":"k"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("kv after call ended = %d, want 401", rec.Code)
	}

	// Service secret alone cannot access KV endpoint.
	req := httptest.NewRequest(http.MethodPost, "/v1/acme/kv", bytes.NewBufferString(`{"op":"get","key":"k"}`))
	req.Header.Set(mods.SecretHeader, secret)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("kv with X-Mods-Secret = %d, want 401", rec.Code)
	}
}

func TestStoreMigrateFromLegacyCoreDBIsOneTimeAndComplete(t *testing.T) {
	ctx := t.Context()

	// Seed a legacy core database containing all four tables.
	legacyDB := openTestDB(t, "legacy-orgs.db")
	legacyStore, err := OpenStore(legacyDB)
	if err != nil {
		t.Fatal(err)
	}
	meta := mods.Meta{Name: "lock", Description: "Locks", Can: []string{"kv"}}
	if _, err := legacyStore.Put("acme", meta, "v1 source", "laptop"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if _, err := legacyStore.Put("acme", meta, "v2 source", "devbox"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := legacyStore.KV("acme", "lock", "set", "held", json.RawMessage(`"path/a"`), nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := legacyStore.Count("acme", "lock", false); err != nil {
		t.Fatal(err)
	}
	if err := legacyStore.Count("acme", "lock", true); err != nil {
		t.Fatal(err)
	}

	// Fresh mods DB migrates all four tables once.
	modsStore, err := OpenStore(openTestDB(t, "mods.db"))
	if err != nil {
		t.Fatal(err)
	}
	n, err := modsStore.MigrateFrom(ctx, legacyDB)
	if err != nil {
		t.Fatalf("MigrateFrom: %v", err)
	}
	if n != 5 { // 1 mod + 1 kv + 2 versions + 1 call count row
		t.Fatalf("migrated %d rows, want 5", n)
	}

	m, src, err := modsStore.Get("acme", "lock")
	if err != nil || m.Author != "devbox" || src != "v2 source" {
		t.Fatalf("migrated mod = %+v, %q, %v", m, src, err)
	}
	val, _, err := modsStore.KV("acme", "lock", "get", "held", nil, nil, 0)
	if err != nil || string(val) != `"path/a"` {
		t.Fatalf("migrated kv = %s, %v", val, err)
	}
	vers, err := modsStore.Versions("acme", "lock", 10)
	if err != nil || len(vers) != 2 {
		t.Fatalf("migrated versions = %+v, %v", vers, err)
	}
	usage, err := modsStore.Usage("acme")
	if err != nil || usage["lock"].Calls != 2 || usage["lock"].Failed != 1 {
		t.Fatalf("migrated usage = %+v, %v", usage, err)
	}

	// Deleting the mod in the new DB and re-running MigrateFrom must NOT resurrect it (one-time).
	if err := modsStore.Delete("acme", "lock"); err != nil {
		t.Fatal(err)
	}
	n2, err := modsStore.MigrateFrom(ctx, legacyDB)
	if err != nil || n2 != 0 {
		t.Fatalf("second MigrateFrom = %d, %v; want 0, nil", n2, err)
	}
	if _, _, err := modsStore.Get("acme", "lock"); !errors.Is(err, mods.ErrNotFound) {
		t.Fatalf("deleted mod was resurrected on second MigrateFrom: %v", err)
	}

	// Migrating from a fresh core DB that has no mod tables is a safe no-op.
	emptyCoreDB := openTestDB(t, "empty-orgs.db")
	freshModsStore, err := OpenStore(openTestDB(t, "fresh-mods.db"))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := freshModsStore.MigrateFrom(ctx, emptyCoreDB); err != nil || n != 0 {
		t.Fatalf("MigrateFrom empty core DB = %d, %v; want 0, nil", n, err)
	}
}

func TestHeartbeatRetriesFailClosedAndShutdownStoppedRetry(t *testing.T) {
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}
	rt, err := NewRuntime("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	const secret = "hb-secret"
	simpleMod := `import { mod } from "@contextdrop/mod"
export default mod({ name: "ping", description: "returns ok", run() { return "ok" } })`

	// 1. First pre-call heartbeat returns 500, second returns 204 -> call retries and succeeds.
	//    Revoke also returns 500 once then 204 -> retries and succeeds.
	//    Shutdown stopped heartbeat returns 500 once then 204 -> retries and succeeds.
	var liveBeats, stopBeats, revokes atomic.Int32
	orgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/mods/heartbeat":
			var in struct {
				InstanceID string `json:"instance_id"`
				Stopped    bool   `json:"stopped"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Stopped {
				if stopBeats.Add(1) == 1 {
					http.Error(w, "temporary failure", http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if liveBeats.Add(1) == 1 {
				http.Error(w, "temporary failure", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/v1/mods/revoke":
			if revokes.Add(1) == 1 {
				http.Error(w, "temporary failure", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(orgSrv.Close)

	store, err := OpenStore(openTestDB(t, "hb-ok.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("acme", mods.Meta{Name: "ping", Description: "returns ok"}, simpleMod, "laptop"); err != nil {
		t.Fatal(err)
	}
	svc := NewService(store, rt, orgSrv.URL, "", secret, nil)
	svc.Timeout = 20 * time.Second

	out, err := svc.Call(t.Context(), "acme", "ping", nil, mods.Caller{Kind: "machine", Machine: "laptop"}, 0, "", nil)
	if err != nil || string(out) != `"ok"` {
		t.Fatalf("Call with 500->204 heartbeat = %s, %v; want \"ok\", nil", out, err)
	}
	if liveBeats.Load() != 2 {
		t.Fatalf("live heartbeat attempts = %d, want 2 (500 then 204)", liveBeats.Load())
	}
	if revokes.Load() != 2 {
		t.Fatalf("revoke attempts = %d, want 2 (500 then 204)", revokes.Load())
	}

	svc.Shutdown(t.Context())
	if stopBeats.Load() != 2 {
		t.Fatalf("stopped heartbeat attempts on Shutdown = %d, want 2 (500 then 204)", stopBeats.Load())
	}

	// 2. Heartbeat always returns 500 -> Call fails closed with unavailable and never starts Deno.
	var alwaysFailBeats atomic.Int32
	brokenOrg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/mods/heartbeat" {
			alwaysFailBeats.Add(1)
		}
		http.Error(w, "org db unavailable", http.StatusInternalServerError)
	}))
	t.Cleanup(brokenOrg.Close)

	store2, err := OpenStore(openTestDB(t, "hb-fail.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store2.Put("acme", mods.Meta{Name: "ping", Description: "returns ok"}, simpleMod, "laptop"); err != nil {
		t.Fatal(err)
	}
	// Pass a nil Runtime: if Call tried to launch Deno it would panic.
	svc2 := NewService(store2, nil, brokenOrg.URL, "", secret, nil)
	_, err = svc2.Call(t.Context(), "acme", "ping", nil, mods.Caller{Kind: "machine", Machine: "laptop"}, 0, "", nil)
	var me *mods.Error
	if !errors.As(err, &me) || me.Code != "unavailable" || !strings.Contains(me.Message, "heartbeat") {
		t.Fatalf("Call with always-500 heartbeat = %v, want unavailable heartbeat error", err)
	}
	if alwaysFailBeats.Load() != controlRetries {
		t.Fatalf("always-500 heartbeat attempts = %d, want %d", alwaysFailBeats.Load(), controlRetries)
	}
	usage, err := store2.Usage("acme")
	if err != nil || usage["ping"].Calls != 0 {
		t.Fatalf("mod call count after failed pre-call heartbeat = %+v, %v; want 0 (Deno never started)", usage["ping"], err)
	}
}
