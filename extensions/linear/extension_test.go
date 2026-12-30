package linear

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// fakeLinearAPI simulates Linear's GraphQL and OAuth token endpoints for unit tests.
type fakeLinearAPI struct {
	mu       sync.Mutex
	orgID    string
	orgName  string
	comments []string
	secret   string
	deleted  []string
	auth     []string
	grants   []string
}

func newFakeLinearAPI(t *testing.T) (*fakeLinearAPI, *httptest.Server) {
	t.Helper()
	f := &fakeLinearAPI{orgID: "lin-org-1", orgName: "Acme"}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeLinearAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/oauth/token" {
		_ = r.ParseForm()
		f.mu.Lock()
		f.grants = append(f.grants, r.PostForm.Get("grant_type"))
		n := len(f.grants)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "tok-" + string(rune('0'+n)),
			"refresh_token": "ref-" + string(rune('0'+n)),
			"expires_in":    86399,
		})
		return
	}
	var in struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	orgID, orgName := f.orgID, f.orgName
	f.mu.Unlock()

	var data any
	switch q := in.Query; {
	case strings.Contains(q, "viewer"):
		data = map[string]any{
			"viewer":       map[string]any{"id": "u-bot", "name": "Ops Bot"},
			"organization": map[string]any{"id": orgID, "name": orgName},
		}
	case strings.Contains(q, "webhookCreate"):
		input := in.Variables["input"].(map[string]any)
		f.mu.Lock()
		f.secret = input["secret"].(string)
		f.mu.Unlock()
		data = map[string]any{"webhookCreate": map[string]any{"success": true, "webhook": map[string]any{"id": "hook-1"}}}
	case strings.Contains(q, "webhookDelete"):
		f.mu.Lock()
		f.deleted = append(f.deleted, in.Variables["id"].(string))
		f.mu.Unlock()
		data = map[string]any{"webhookDelete": map[string]any{"success": true}}
	case strings.Contains(q, "commentCreate"):
		input := in.Variables["input"].(map[string]any)
		f.mu.Lock()
		f.comments = append(f.comments, input["body"].(string))
		n := len(f.comments)
		f.mu.Unlock()
		data = map[string]any{"commentCreate": map[string]any{"success": true, "comment": map[string]any{"id": "c-" + string(rune('0'+n)), "url": "https://linear.app/x"}}}
	case strings.Contains(q, "issue("):
		data = map[string]any{"issue": map[string]any{"id": "issue-uuid", "identifier": "ENG-1", "url": "https://linear.app/acme/issue/ENG-1"}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

type memHost struct {
	sdk.Host
	mu     sync.Mutex
	states map[string]json.RawMessage
	keys   map[string]string
	seen   map[string]bool
	sent   []string
}

func newMemHost() *memHost {
	return &memHost{
		states: map[string]json.RawMessage{},
		keys:   map[string]string{},
		seen:   map[string]bool{},
	}
}

func (m *memHost) Authed(fn func(http.ResponseWriter, *http.Request, sdk.Caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		fn(w, r, sdk.NewCaller(r.PathValue("org"), "laptop", "", nil))
	}
}
func (m *memHost) Approved(http.ResponseWriter, *http.Request, sdk.Caller, string, string) bool {
	return true
}
func (m *memHost) Each(_ string, fn func(string, json.RawMessage) error) error {
	m.mu.Lock()
	cp := make(map[string]json.RawMessage, len(m.states))
	for k, v := range m.states {
		cp[k] = append([]byte(nil), v...)
	}
	m.mu.Unlock()
	for org, raw := range cp {
		if err := fn(org, raw); err != nil {
			return err
		}
	}
	return nil
}
func (m *memHost) Get(_, org string, v any) (bool, error) {
	m.mu.Lock()
	raw, ok := m.states[org]
	m.mu.Unlock()
	if !ok {
		return false, nil
	}
	return true, json.Unmarshal(raw, v)
}
func (m *memHost) Update(_ context.Context, _, org string, v any, fn func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if raw, ok := m.states[org]; ok {
		if err := json.Unmarshal(raw, v); err != nil {
			return err
		}
	}
	if err := fn(); err != nil {
		return err
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	m.states[org] = raw
	return nil
}
func (m *memHost) Claim(_, key, org string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if prev, ok := m.keys[key]; ok && prev != org {
		return sdk.ErrTaken
	}
	m.keys[key] = org
	return nil
}
func (m *memHost) Release(_, key, org string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.keys[key] == org {
		delete(m.keys, key)
	}
	return nil
}
func (m *memHost) Owner(_, key string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	org, ok := m.keys[key]
	return org, ok, nil
}
func (m *memHost) Once(_, id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen[id] {
		return false
	}
	m.seen[id] = true
	return true
}
func (m *memHost) Seal(plain string) (string, error) { return "sealed:" + plain, nil }
func (m *memHost) Unseal(sealed string) (string, error) {
	return strings.TrimPrefix(sealed, "sealed:"), nil
}
func (m *memHost) PublicURL() string         { return "https://core.example" }
func (m *memHost) Style(string) string       { return "" }
func (m *memHost) AsApp(string, string) bool { return false }
func (m *memHost) HandOff(http.ResponseWriter, *http.Request) bool {
	return false
}
func (m *memHost) Connection(*http.Request, string, string, string, string, bool) {}
func (m *memHost) Log() *slog.Logger                                              { return slog.Default() }
func (m *memHost) Deliver(_ context.Context, org, agent, text, from string) *agentapi.Error {
	m.mu.Lock()
	m.sent = append(m.sent, org+":"+agent+":"+text)
	m.mu.Unlock()
	return nil
}

func waitUntil(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestManifestValidatesAndCommandsWorkInProcess(t *testing.T) {
	fl, linSrv := newFakeLinearAPI(t)
	h := newMemHost()
	ext := &Ext{API: linSrv.URL}
	mux := http.NewServeMux()
	if err := ext.Register(mux, h); err != nil {
		t.Fatal(err)
	}
	m := ext.Manifest()
	if err := m.Validate(); err != nil {
		t.Fatalf("Manifest.Validate: %v", err)
	}

	caller := sdk.NewCaller("acme", "laptop", "", nil)
	ctx := context.Background()

	// API-key fallback mode (no ClientID): install returns StepForm, then FormValues["key"] connects.
	formRes, err := ext.HandleCommand(ctx, sdk.CommandRequest{Org: "acme", Caller: caller, Command: []string{"install"}})
	if err != nil || formRes.Done || len(formRes.Steps) != 1 || formRes.Steps[0].Kind != sdk.StepForm {
		t.Fatalf("api-key fallback form = %+v, %v", formRes, err)
	}
	doneRes, err := ext.HandleCommand(ctx, sdk.CommandRequest{
		Org:        "acme",
		Caller:     caller,
		Command:    []string{"install"},
		FormValues: map[string]string{"key": "lin_api_secret"},
	})
	if err != nil || !doneRes.Done || !strings.Contains(doneRes.Steps[0].Text, "Acme") {
		t.Fatalf("api-key form submit = %+v, %v", doneRes, err)
	}

	// Status and uninstall via HandleCommand.
	statusRes, err := ext.HandleCommand(ctx, sdk.CommandRequest{Org: "acme", Caller: caller, Command: []string{"status"}})
	if err != nil || !strings.Contains(statusRes.Steps[0].Text, "Acme") {
		t.Fatalf("status command = %+v, %v", statusRes, err)
	}
	if _, err := ext.HandleCommand(ctx, sdk.CommandRequest{Org: "acme", Caller: caller, Command: []string{"uninstall"}}); err != nil {
		t.Fatalf("api-key uninstall: %v", err)
	}
	fl.mu.Lock()
	deleted := slices.Clone(fl.deleted)
	fl.mu.Unlock()
	if !slices.Contains(deleted, "hook-1") {
		t.Fatalf("expected webhook hook-1 deleted on uninstall, got %v", deleted)
	}
}

func TestBackgroundDailyTokenRefreshAndRoutePruning(t *testing.T) {
	fl, linSrv := newFakeLinearAPI(t)
	h := newMemHost()
	ext := &Ext{
		ClientID:        "lin-cid",
		ClientSecret:    "lin-cs",
		WebhookSecret:   "app-hook",
		API:             linSrv.URL,
		TokenURL:        linSrv.URL + "/oauth/token",
		RefreshInterval: 20 * time.Millisecond,
		RefreshWindow:   2 * time.Hour,
	}
	if err := ext.Register(http.NewServeMux(), h); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := ext.FinishConnect(httptest.NewRequest("GET", "/?code=c1", nil), "acme", "Ada", "c1"); err != nil {
		t.Fatal(err)
	}
	if err := ext.update(ctx, "acme", func(st *state) error {
		st.Installs[0].Expires = time.Now().Add(30 * time.Minute)
		st.Routes = []Route{
			{Org: "acme", IssueID: "issue-old", Identifier: "ENG-OLD", Agents: []string{"laptop/cc-old"}, At: time.Now().Add(-31 * 24 * time.Hour)},
			{Org: "acme", IssueID: "issue-new", Identifier: "ENG-NEW", Agents: []string{"laptop/cc-new"}, At: time.Now().Add(-time.Hour)},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		ext.Run(runCtx)
		close(done)
	}()

	waitUntil(t, "background token refresh", func() bool {
		fl.mu.Lock()
		defer fl.mu.Unlock()
		return len(fl.grants) >= 2 && fl.grants[1] == "refresh_token"
	})
	cancel()
	<-done

	if _, perr := ext.Send(ctx, sdk.NewCaller("acme", "laptop", "", nil), "linear:ENG-1", "hi", "laptop", ""); perr != nil {
		t.Fatalf("Send after background refresh: %v", perr)
	}
	fl.mu.Lock()
	lastAuth := fl.auth[len(fl.auth)-1]
	fl.mu.Unlock()
	if lastAuth != "Bearer tok-2" {
		t.Fatalf("last auth = %q, want Bearer tok-2", lastAuth)
	}
	if _, ok := ext.routed("acme", "issue-old"); ok {
		t.Fatal("expired >30d route was not pruned")
	}
	if _, ok := ext.routed("acme", "issue-new"); !ok {
		t.Fatal("active route was lost")
	}
}

// ExpireTokenForTest marks an org's OAuth token as expired, so the next call refreshes it.
func (e *Ext) ExpireTokenForTest(org string) {
	_ = e.update(context.Background(), org, func(st *state) error {
		for i := range st.Installs {
			st.Installs[i].Expires = time.Now().Add(-time.Minute)
		}
		return nil
	})
}
