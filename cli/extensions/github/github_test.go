package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

type memoryHost struct {
	extensionapi.Host
	record install
	seen   map[string]bool
}

func (h *memoryHost) Get(_, _ string, v any) (bool, error) {
	*v.(*install) = h.record
	return h.record.Account != "", nil
}
func (h *memoryHost) Update(_ context.Context, _, _ string, v any, fn func() error) error {
	p := v.(*install)
	*p = h.record
	if err := fn(); err != nil {
		return err
	}
	h.record = *p
	return nil
}
func (h *memoryHost) Claim(_, _, _ string) error   { return nil }
func (h *memoryHost) Release(_, _, _ string) error { return nil }
func (h *memoryHost) Seal(s string) (string, error) {
	return "sealed." + base64.RawURLEncoding.EncodeToString([]byte(s)), nil
}
func (h *memoryHost) Unseal(s string) (string, error) {
	if !strings.HasPrefix(s, "sealed.") {
		return "", errors.New("not sealed")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, "sealed."))
	return string(b), err
}
func (h *memoryHost) Once(_, id string) bool {
	if h.seen == nil {
		h.seen = make(map[string]bool)
	}
	seen := h.seen[id]
	h.seen[id] = true
	return !seen
}
func (h *memoryHost) Owner(_, key string) (string, bool, error) {
	if key == fmt.Sprint(h.record.ID) {
		return "acme", true, nil
	}
	return "", false, nil
}
func (h *memoryHost) HandOff(http.ResponseWriter, *http.Request) bool { return false }
func keyForTest(t *testing.T) (App, *rsa.PrivateKey) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return App{Slug: "cdrop", ClientID: "app-id", ClientSecret: "secret", PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))}, k
}
func TestAppAuthorizationAndCloneGrants(t *testing.T) {
	app, key := keyForTest(t)
	host := &memoryHost{}
	var isAdmin bool
	var minted []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			fmt.Fprint(w, `{"access_token":"user-auth"}`)
		case "/app/installations/42", "/app/installations/42/access_tokens":
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			parts := strings.Split(token, ".")
			if len(parts) != 3 {
				t.Error("expected JWT")
				w.WriteHeader(403)
				return
			}
			digest := sha256.Sum256([]byte(strings.Join(parts[:2], ".")))
			sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
			if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
				t.Error(err)
			}
			if r.Method == "GET" {
				fmt.Fprint(w, `{"account":{"type":"Organization","login":"Octo"}}`)
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			minted = append(minted, body)
			json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("short-%d", len(minted)), "expires_at": time.Now().Add(time.Hour)})
		case "/user/installations/42/repositories":
			if r.Header.Get("Authorization") != "Bearer user-auth" {
				t.Error("wrong user credential")
			}
			fmt.Fprint(w, `{"repositories":[]}`)
		case "/user/memberships/orgs/Octo":
			role := "member"
			if isAdmin {
				role = "admin"
			}
			fmt.Fprintf(w, `{"role":%q,"state":"active"}`, role)
		case "/installation/repositories":
			fmt.Fprint(w, `{"repositories":[{"full_name":"Octo/One"},{"full_name":"Octo/Two"}]}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	e := Ext{App: app, host: host, base: server.URL, login: server.URL, tokens: map[tokenKey]cachedToken{}}
	state, _ := extensionapi.SealState(host, time.Now().Add(time.Minute), "github.install", "acme", "machine")
	callback := func(state string) int {
		r := httptest.NewRequest("GET", "/v1/github/oauth?installation_id=42&code=ok&state="+url.QueryEscape(state), nil)
		w := httptest.NewRecorder()
		e.callback(w, r)
		return w.Code
	}
	if callback("bad") != 400 || callback(state) != 403 || host.record.ID != 0 {
		t.Fatal("unverified installation accepted")
	}
	isAdmin = true
	if callback(state) != 400 {
		t.Fatal("replayed state accepted")
	}
	state, _ = extensionapi.SealState(host, time.Now().Add(2*time.Minute), "github.install", "acme", "machine")
	if callback(state) != 200 || host.record.ID != 42 {
		t.Fatal("verified installation missing")
	}
	grant, err := e.Clone(t.Context(), "acme", "agent-id", []string{"octo/one"})
	if err != nil || len(grant) != 1 {
		t.Fatal(grant, err)
	}
	if !slices.Equal(grant[0].Repos, []string{"octo/one"}) || !reflect.DeepEqual(minted[1], map[string]any{"permissions": map[string]any{"contents": "read"}, "repositories": []any{"one"}}) {
		t.Fatal(minted, grant[0].Repos)
	}
	again, err := e.Clone(t.Context(), "acme", "agent-id", []string{"octo/one"})
	if err != nil || again[0].Token != grant[0].Token || len(minted) != 2 {
		t.Fatal("clone token not reused", err)
	}
	for key, entry := range e.tokens {
		if key.agent == "agent-id" {
			entry.expires = time.Now().Add(-time.Second)
			e.tokens[key] = entry
		}
	}
	renewed, err := e.Clone(t.Context(), "acme", "agent-id", []string{"octo/one"})
	if err != nil || len(renewed) != 1 || renewed[0].Token == grant[0].Token {
		t.Fatal("expired clone token reused", err)
	}
	e.ForgetAgent("acme", "agent-id")
	if _, err = e.Clone(t.Context(), "acme", "agent-id", []string{"octo/two"}); err != nil || len(minted) != 4 {
		t.Fatal("changed grant", err)
	}
	serverToken, err := e.mint(t.Context(), "acme", host.record, "", []string{"octo/one"}, "squash_merge_pr")
	if err != nil || len(minted) != 5 || !reflect.DeepEqual(minted[4], object{"permissions": object{"contents": "write", "pull_requests": "read", "checks": "read", "statuses": "read"}, "repositories": []any{"one"}}) {
		t.Fatal("write credential scope", err, minted)
	}
	clone, err := e.Clone(t.Context(), "acme", "agent-id", []string{"octo/one"})
	if err != nil || len(clone) != 1 || clone[0].Token == serverToken || !reflect.DeepEqual(minted[len(minted)-1]["permissions"], object{"contents": "read"}) {
		t.Fatal("clone credential reused write authority", err)
	}
}
func TestPATScopeAndIssues(t *testing.T) {
	host := &memoryHost{}
	var read int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"octo"}`)
		case "/user/repos":
			fmt.Fprint(w, `[{"full_name":"octo/one"}]`)
		case "/repos/octo/one/issues":
			read++
			fmt.Fprint(w, `[{"number":3,"pull_request":{}},{"number":2,"title":"An issue"}]`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	e := Ext{host: host, base: server.URL}
	if err := e.SetupForm(t.Context(), "acme", "owner", map[string]string{"token": "github_pat_fixture"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(host.record.PAT, "github_pat") || host.record.ID != 0 {
		t.Fatal("PAT storage")
	}
	if g, err := e.Clone(t.Context(), "acme", "agent", []string{"*"}); err != nil || g != nil {
		t.Fatal("PAT handed to worker")
	}
	in := Input{Repo: "octo/one", Kind: "issues", Limit: 1}
	if _, err := e.execute(t.Context(), "acme", nil, "list", in); err == nil {
		t.Fatal("no grant accepted")
	}
	out, err := e.execute(t.Context(), "acme", []string{"octo/one"}, "list", in)
	if err != nil {
		t.Fatal(err)
	}
	rows := out.([]object)
	if len(rows) != 1 || rows[0]["title"] != "An issue" {
		t.Fatal(rows)
	}
	in.Repo = "other/public"
	if _, err = e.execute(t.Context(), "acme", []string{"*"}, "list", in); err == nil || read != 1 {
		t.Fatal("catalog bypass")
	}
}
func TestPRViewsAndPinnedCursor(t *testing.T) {
	sha := strings.Repeat("a", 40)
	deny := false
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/pulls/1"):
			fmt.Fprintf(w, `{"head":{"sha":%q},"base":{"repo":{"private":true}}}`, sha)
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			if deny {
				w.WriteHeader(403)
				return
			}
			fmt.Fprint(w, `{"check_runs":[{"name":"Bugbot","output":{"summary":"finding"},"details_url":"https://github.com/o/r/actions/runs/123/job/456"}]}`)
		case r.URL.Path == "/graphql":
			fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[{"isOutdated":true,"isResolved":false}],"pageInfo":{"hasNextPage":true,"endCursor":"t2"}}}}}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	c := apiClient{s.URL, "t"}
	in := Input{Repo: "o/r", PR: 1}
	out, err := c.readPR(t.Context(), in, false)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	for _, want := range []string{`"run_id":123`, `"job_id":456`, `"summary":"finding"`, `"isOutdated":true`, `"isResolved":false`} {
		if !strings.Contains(string(b), want) {
			t.Error(string(b))
		}
	}
	deny = true
	in.View = "checks"
	out, err = c.readPR(t.Context(), in, true)
	if err != nil || out.(object)["checks"] != "Checks: unavailable (private repo check-runs require GitHub App)" {
		t.Fatal(out, err)
	}
	in.View = "threads"
	out, err = c.readPR(t.Context(), in, false)
	if err != nil {
		t.Fatal(err)
	}
	in.Cursor = out.(object)["cursor"].(string)
	sha = strings.Repeat("b", 40)
	if _, err = c.readPR(t.Context(), in, false); err == nil {
		t.Fatal("stale cursor accepted")
	}
}
func TestFileDirectoryAndWorkflowOnMain(t *testing.T) {
	const fileText = "A repository note long enough for GitHub to wrap the base64 response."
	encoded := base64.StdEncoding.EncodeToString([]byte(fileText))
	wrapped := encoded[:60] + "\n" + encoded[60:] + "\n"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/contents/docs":
			if r.URL.Query().Get("ref") != "v1" {
				t.Error("missing ref")
			}
			fmt.Fprint(w, `[{"name":"note","type":"file","path":"docs/note"}]`)
		case "/repos/o/r/contents/docs/note":
			if err := json.NewEncoder(w).Encode(object{"path": "docs/note", "encoding": "base64", "content": wrapped, "size": len(fileText)}); err != nil {
				t.Error(err)
			}
		case "/repos/o/r/actions/runs":
			if r.URL.Query().Get("branch") != "main" {
				t.Error("missing branch")
			}
			fmt.Fprint(w, `{"workflow_runs":[{"id":11,"head_branch":"main"}]}`)
		case "/repos/o/r/actions/runs/11/jobs":
			fmt.Fprint(w, `{"total_count":1,"jobs":[{"id":22,"name":"build","run_id":11}]}`)
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	c := apiClient{base: s.URL}
	for _, tc := range []struct {
		tool  string
		input Input
		want  string
	}{
		{"read_file", Input{Repo: "o/r", Path: "docs", Ref: "v1"}, `"type":"file"`},
		{"read_file", Input{Repo: "o/r", Path: "docs/note"}, `"content":"` + fileText + `"`},
		{"list_runs", Input{Repo: "o/r", Ref: "main", IncludeJobs: true}, `"job_id":22`},
	} {
		out, err := c.run(t.Context(), tc.tool, tc.input, false)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(out)
		if !strings.Contains(string(b), tc.want) {
			t.Fatal(string(b))
		}
	}
}

func TestLogRedirectDoesNotForwardCredential(t *testing.T) {
	sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("credential on signed redirect")
		}
		fmt.Fprint(w, "first\n\x1b[31msecond\x1b[0m\nthird\n")
	}))
	defer sink.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer org-token" {
			t.Error("missing org credential")
		}
		http.Redirect(w, r, sink.URL+"/file?signature=fake", 302)
	}))
	defer api.Close()
	before := transport
	transport = &http.Client{Transport: sink.Client().Transport, CheckRedirect: before.CheckRedirect}
	defer func() { transport = before }()
	out, err := (apiClient{api.URL, "org-token"}).logTail(t.Context(), Input{Repo: "o/r", JobID: 4, Tail: 2})
	if err != nil || out.(object)["text"] != "second\nthird" {
		t.Fatal(out, err)
	}
}

func (*memoryHost) Approved(http.ResponseWriter, *http.Request, extensionapi.Caller, string, string) bool {
	return true
}

func TestGitHubConnectionChoices(t *testing.T) {
	app, _ := keyForTest(t)
	env := map[string]string{
		"CONTEXT_DROP_GITHUB_APP_SLUG":          app.Slug,
		"CONTEXT_DROP_GITHUB_APP_CLIENT_ID":     app.ClientID,
		"CONTEXT_DROP_GITHUB_APP_CLIENT_SECRET": app.ClientSecret,
		"CONTEXT_DROP_GITHUB_APP_PRIVATE_KEY":   app.PrivateKey,
	}
	cfg := extensionapi.BuildContext{HasTokenKey: true, Getenv: func(k string) string { return env[k] }}
	ext, err := Build(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	e := ext.(*Ext)
	h := &memoryHost{}
	e.host = h
	s := e.Summary(t.Context(), "acme")
	if s.Connected || !s.Connect || s.ConnectLabel != "Connect GitHub" || len(s.Form) != 0 || s.FormLink != "" {
		t.Fatalf("disconnected card: %+v", s)
	}
	req := extensionapi.CommandRequest{Command: []string{"install"}, Caller: extensionapi.Caller{Org: "acme", Machine: "owner"}}
	res, err := e.HandleCommand(t.Context(), req)
	if err != nil || len(res.Steps) != 1 || res.Steps[0].Kind != extensionapi.StepOpenAndWait || !strings.HasPrefix(res.Steps[0].URL, "https://github.com/apps/cdrop/installations/new?state=") {
		t.Fatalf("install: %+v, %v", res, err)
	}
	h.record = install{Account: "octo", PAT: "sealed"}
	if s := e.Summary(t.Context(), "acme"); !s.Connected || !s.Connect || s.ConnectLabel != "Switch to GitHub App" {
		t.Fatalf("existing connection: %+v", s)
	}
	delete(env, "CONTEXT_DROP_GITHUB_APP_PRIVATE_KEY")
	if _, err := Build(t.Context(), cfg); err == nil {
		t.Fatal("accepted partial App settings")
	}
	clear(env)
	ext, err = Build(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	e = ext.(*Ext)
	e.host = &memoryHost{}
	if s := e.Summary(t.Context(), "acme"); s.Connect || len(s.Form) != 0 || s.Setup != "" || s.Detail == "" {
		t.Fatalf("missing App: %+v", s)
	}
	if res, err := e.HandleCommand(t.Context(), req); err == nil || len(res.Steps) != 0 {
		t.Fatalf("implicit fallback: %+v, %v", res, err)
	}
	req.Flags = map[string]any{"token": true}
	res, err = e.HandleCommand(t.Context(), req)
	if err != nil || len(res.Steps) != 1 || res.Steps[0].Kind != extensionapi.StepForm || !res.Steps[0].Fields[0].Secret {
		t.Fatalf("explicit --token: %+v, %v", res, err)
	}
}
