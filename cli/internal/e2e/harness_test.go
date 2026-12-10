package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/pool"
)

// ── Shared binary build cache (built once per `go test` run) ────────────────

type builtBinaries struct {
	dir    string
	stub   string // directory containing no-op open / xdg-open scripts
	cdrop  string
	server string
	mods   string
	linear string
	slack  string
}

var (
	binOnce sync.Once
	binSet  builtBinaries
	binErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if binSet.dir != "" {
		_ = os.RemoveAll(binSet.dir)
	}
	os.Exit(code)
}

func requireDenoAndBinaries(t *testing.T) builtBinaries {
	t.Helper()
	denoPath := strings.TrimSpace(os.Getenv("CONTEXT_DROP_DENO"))
	if denoPath == "" {
		denoPath = "deno"
	}
	if _, err := exec.LookPath(denoPath); err != nil {
		t.Skipf("deno (%q) not found; skipping stack end-to-end test: %v", denoPath, err)
	}
	binOnce.Do(func() {
		dir, err := os.MkdirTemp("", "cdrop-e2e-bins-*")
		if err != nil {
			binErr = err
			return
		}
		stub := filepath.Join(dir, "stub-bin")
		if err := os.MkdirAll(stub, 0o755); err != nil {
			binErr = err
			return
		}
		for _, opener := range []string{"open", "xdg-open"} {
			p := filepath.Join(stub, opener)
			if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				binErr = err
				return
			}
		}
		// Isolate test `cdrop` invocations from any live `opencode serve` process on the host.
		if err := os.WriteFile(filepath.Join(stub, "opencode"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			binErr = err
			return
		}

		// cli/ is two levels up from cli/internal/e2e.
		cliDir, err := filepath.Abs(filepath.Join("..", ".."))
		if err != nil {
			binErr = err
			return
		}
		targets := []struct {
			out *string
			bin string
			pkg string
		}{
			{&binSet.cdrop, "cdrop", "./cmd/cdrop"},
			{&binSet.server, "context-drop-server", "./cmd/context-drop-server"},
			{&binSet.mods, "context-drop-mods", "./cmd/context-drop-mods"},
			{&binSet.linear, "context-drop-linear", "./cmd/context-drop-linear"},
			{&binSet.slack, "context-drop-slack", "./cmd/context-drop-slack"},
		}
		for _, tg := range targets {
			outPath := filepath.Join(dir, tg.bin)
			cmd := exec.Command("go", "build", "-o", outPath, tg.pkg)
			cmd.Dir = cliDir
			if out, err := cmd.CombinedOutput(); err != nil {
				binErr = fmt.Errorf("go build %s: %w\n%s", tg.pkg, err, out)
				return
			}
			*tg.out = outPath
		}
		binSet.dir = dir
		binSet.stub = stub
	})
	if binErr != nil {
		t.Fatalf("build binaries: %v", binErr)
	}
	return binSet
}

// ── Polling helpers (never blind sleeps) ────────────────────────────────────

func poll(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate loopback port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// ── Managed real binary process ─────────────────────────────────────────────

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type managedProc struct {
	name      string
	bin       string
	env       []string
	healthURL string

	mu     sync.Mutex
	cmd    *exec.Cmd
	done   chan error
	output *syncBuffer
}

func startManagedProc(t *testing.T, name, bin string, env []string, healthURL string) *managedProc {
	t.Helper()
	p := &managedProc{
		name:      name,
		bin:       bin,
		env:       append([]string(nil), env...),
		healthURL: healthURL,
		output:    &syncBuffer{},
	}
	if err := p.Start(t); err != nil {
		t.Fatalf("start %s: %v\nlogs:\n%s", name, err, p.output.String())
	}
	t.Cleanup(func() {
		p.Stop()
		if t.Failed() {
			t.Logf("=== %s logs ===\n%s", p.name, p.output.String())
		}
	})
	return p
}

func (p *managedProc) Start(t *testing.T) error {
	t.Helper()
	p.mu.Lock()
	cmd := exec.Command(p.bin)
	cmd.Env = append(os.Environ(), p.env...)
	cmd.Stdout = p.output
	cmd.Stderr = p.output
	if err := cmd.Start(); err != nil {
		p.mu.Unlock()
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	p.cmd = cmd
	p.done = done
	p.mu.Unlock()

	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case err := <-done:
			return fmt.Errorf("%s exited before becoming healthy: %v", p.name, err)
		default:
		}
		resp, err := client.Get(p.healthURL)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not answer 200 at %s within 15s", p.name, p.healthURL)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (p *managedProc) Kill() {
	p.mu.Lock()
	cmd := p.cmd
	done := p.done
	p.cmd = nil
	p.done = nil
	p.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
}

func (p *managedProc) Stop() {
	p.mu.Lock()
	cmd := p.cmd
	done := p.done
	p.cmd = nil
	p.done = nil
	p.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if done != nil {
		select {
		case <-done:
			return
		case <-time.After(5 * time.Second):
		}
	}
	_ = cmd.Process.Kill()
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}

// ── Full multi-binary stack fixture ─────────────────────────────────────────

const (
	testAdminToken    = "e2e-admin-token"
	testOldTokenKey   = "e2e-old-core-token-key-1111"
	testNewSlackKey   = "e2e-new-slack-token-key-2222"
	testLinearKey     = "e2e-linear-token-key-3333"
	testModsSecret    = "e2e-mods-shared-secret"
	testLinearSecret  = "e2e-linear-ext-hmac-secret"
	testSlackSecret   = "e2e-slack-ext-hmac-secret"
	testHostSecret    = "e2e-ext-host-signing-secret"
	testLinearWebhook = "e2e-linear-app-webhook-secret"
	testWorkerSecret  = "e2e-agents-worker-secret"
	testSharedSlackID = "shared-slack-cid"
	testSharedSlackCS = "shared-slack-csec"
	testSharedSlackSS = "shared-slack-ssec"
)

type e2eStack struct {
	t      *testing.T
	bins   builtBinaries
	dir    string
	coreDB string

	github *logintest.Provider
	slack  *fakeSlackAPI
	linear *fakeLinearAPI
	worker *fakeAgentsWorker

	coreURL   string
	modsURL   string
	linearURL string
	slackURL  string

	modsProc   *managedProc
	linearProc *managedProc
	slackProc  *managedProc
	coreProc   *managedProc
}

func startStack(t *testing.T) *e2eStack {
	t.Helper()
	bins := requireDenoAndBinaries(t)
	dir := t.TempDir()

	gh := logintest.New()
	t.Cleanup(gh.Close)
	fSlack := newFakeSlackAPI()
	t.Cleanup(fSlack.Close)
	fLinear := newFakeLinearAPI()
	t.Cleanup(fLinear.Close)
	fWorker := newFakeAgentsWorker(testWorkerSecret)
	t.Cleanup(fWorker.Close)

	corePort := freePort(t)
	modsPort := freePort(t)
	linearPort := freePort(t)
	slackPort := freePort(t)

	coreAddr := fmt.Sprintf("127.0.0.1:%d", corePort)
	modsAddr := fmt.Sprintf("127.0.0.1:%d", modsPort)
	linearAddr := fmt.Sprintf("127.0.0.1:%d", linearPort)
	slackAddr := fmt.Sprintf("127.0.0.1:%d", slackPort)

	coreURL := "http://" + coreAddr
	modsURL := "http://" + modsAddr
	linearURL := "http://" + linearAddr
	slackURL := "http://" + slackAddr

	coreDB := filepath.Join(dir, "orgs.db")
	modsDB := filepath.Join(dir, "mods.db")
	linearDB := filepath.Join(dir, "linear.db")
	slackDB := filepath.Join(dir, "slack.db")

	modsProc := startManagedProc(t, "context-drop-mods", bins.mods, []string{
		"CONTEXT_DROP_MODS_ADDR=" + modsAddr,
		"CONTEXT_DROP_MODS_SECRET=" + testModsSecret,
		"CONTEXT_DROP_MODS_DB=" + modsDB,
		"CONTEXT_DROP_MODS_API_BASE=" + coreURL,
	}, modsURL+"/healthz")

	linearProc := startManagedProc(t, "context-drop-linear", bins.linear, []string{
		"CONTEXT_DROP_LINEAR_ADDR=" + linearAddr,
		"CONTEXT_DROP_LINEAR_SECRET=" + testLinearSecret,
		"CONTEXT_DROP_LINEAR_DB=" + linearDB,
		"CONTEXT_DROP_LINEAR_TOKEN_KEY=" + testLinearKey,
		"CONTEXT_DROP_LINEAR_PUBLIC_URL=" + coreURL,
		"CONTEXT_DROP_LINEAR_CLIENT_ID=lin-e2e-cid",
		"CONTEXT_DROP_LINEAR_CLIENT_SECRET=lin-e2e-csec",
		"CONTEXT_DROP_LINEAR_WEBHOOK_SECRET=" + testLinearWebhook,
		"CONTEXT_DROP_LINEAR_API_URL=" + fLinear.URL + "/graphql",
		"CONTEXT_DROP_LINEAR_TOKEN_URL=" + fLinear.URL + "/oauth/token",
		"CONTEXT_DROP_HOST_URL=" + coreURL,
		"CONTEXT_DROP_HOST_SECRET=" + testHostSecret,
	}, linearURL+"/healthz")

	slackProc := startManagedProc(t, "context-drop-slack", bins.slack, []string{
		"CONTEXT_DROP_SLACK_ADDR=" + slackAddr,
		"CONTEXT_DROP_SLACK_DATABASE_URL=" + slackDB,
		"CONTEXT_DROP_SLACK_TOKEN_KEY=" + testNewSlackKey,
		"CONTEXT_DROP_LEGACY_TOKEN_KEY=" + testOldTokenKey,
		"CONTEXT_DROP_SLACK_SECRET=" + testSlackSecret,
		"CONTEXT_DROP_BASE_URL=" + coreURL,
		"CONTEXT_DROP_HOST_URL=" + coreURL,
		"CONTEXT_DROP_HOST_SECRET=" + testHostSecret,
		"CONTEXT_DROP_SLACK_API_URL=" + fSlack.URL,
	}, slackURL+"/healthz")

	coreProc := startManagedProc(t, "context-drop-server", bins.server, []string{
		"CONTEXT_DROP_ADDR=" + coreAddr,
		"CONTEXT_DROP_BASE_URL=" + coreURL,
		"CONTEXT_DROP_DATA_DIR=" + filepath.Join(dir, "data"),
		"CONTEXT_DROP_ORG_STATE=" + coreDB,
		"CONTEXT_DROP_ADMIN_TOKEN=" + testAdminToken,
		"CONTEXT_DROP_TOKEN_KEY=" + testOldTokenKey,
		"CONTEXT_DROP_HOST_SECRET=" + testHostSecret,
		"CONTEXT_DROP_MODS_URL=" + modsURL,
		"CONTEXT_DROP_MODS_SECRET=" + testModsSecret,
		"CONTEXT_DROP_MODS_API=" + coreURL,
		"CONTEXT_DROP_LINEAR_URL=" + linearURL,
		"CONTEXT_DROP_LINEAR_SECRET=" + testLinearSecret,
		"CONTEXT_DROP_SLACK_URL=" + slackURL,
		"CONTEXT_DROP_SLACK_SECRET=" + testSlackSecret,
		"CONTEXT_DROP_SLACK_API_URL=" + fSlack.URL,
		"CONTEXT_DROP_SLACK_CLIENT_ID=" + testSharedSlackID,
		"CONTEXT_DROP_SLACK_CLIENT_SECRET=" + testSharedSlackCS,
		"CONTEXT_DROP_SLACK_SIGNING_SECRET=" + testSharedSlackSS,
		"CONTEXT_DROP_GITHUB_CLIENT_ID=" + gh.ClientID,
		"CONTEXT_DROP_GITHUB_CLIENT_SECRET=" + gh.ClientSecret,
		"CONTEXT_DROP_GITHUB_URL=" + gh.URL,
		"CONTEXT_DROP_GITHUB_API_URL=" + gh.URL + "/api",
		"CONTEXT_DROP_AGENTS_WORKER=" + fWorker.URL,
		"CONTEXT_DROP_AGENTS_WORKER_TOKEN=" + testWorkerSecret,
		"CONTEXT_DROP_AGENTS_API=" + coreURL,
		"CONTEXT_DROP_AGENTS_KEY=sk-e2e-test-model-key",
		"CONTEXT_DROP_AGENTS_PROVIDER=openai",
		"CONTEXT_DROP_AGENTS_MODEL=gpt-4o-mini",
		"CONTEXT_DROP_E2B_KEY=e2b-e2e-test-key",
	}, coreURL+"/healthz")

	return &e2eStack{
		t:          t,
		bins:       bins,
		dir:        dir,
		coreDB:     coreDB,
		github:     gh,
		slack:      fSlack,
		linear:     fLinear,
		worker:     fWorker,
		coreURL:    coreURL,
		modsURL:    modsURL,
		linearURL:  linearURL,
		slackURL:   slackURL,
		modsProc:   modsProc,
		linearProc: linearProc,
		slackProc:  slackProc,
		coreProc:   coreProc,
	}
}

// adminDo calls an admin-token-authenticated endpoint on context-drop-server.
func (s *e2eStack) adminDo(t *testing.T, method, path string, in, out any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatalf("marshal %s: %v", path, err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.coreURL+path, body)
	if err != nil {
		t.Fatalf("request %s: %v", path, err)
	}
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			t.Fatalf("unmarshal %s %s: %v (body=%s)", method, path, err, data)
		}
	}
	return resp.StatusCode, data
}

// ── Owner browser session (cookie jar + CSRF) ───────────────────────────────

type ownerBrowser struct {
	t      *testing.T
	origin string
	client *http.Client
}

func (s *e2eStack) signInOwner(t *testing.T, person logintest.Person) *ownerBrowser {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	cl := &http.Client{Jar: jar, Timeout: 15 * time.Second}
	s.github.Seat(person)
	resp, err := cl.Get(s.coreURL + "/auth/github/start?next=/")
	if err != nil {
		t.Fatalf("owner sign in: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("owner sign in status=%d url=%s", resp.StatusCode, resp.Request.URL)
	}
	b := &ownerBrowser{t: t, origin: s.coreURL, client: cl}
	var me struct {
		User *struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"user"`
	}
	if code, body := b.api(http.MethodGet, "me", nil, &me); code != http.StatusOK || me.User == nil {
		t.Fatalf("verify owner /api/me: status=%d body=%s", code, body)
	}
	return b
}

func (b *ownerBrowser) api(method, path string, in, out any) (int, []byte) {
	b.t.Helper()
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			b.t.Fatalf("marshal %s: %v", path, err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, b.origin+"/api/"+path, body)
	if err != nil {
		b.t.Fatalf("new req %s: %v", path, err)
	}
	req.Header.Set("X-Context-Drop", "web")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatalf("api %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			b.t.Fatalf("unmarshal %s %s: %v (body=%s)", method, path, err, data)
		}
	}
	return resp.StatusCode, data
}

func (b *ownerBrowser) approveCode(code string) {
	b.t.Helper()
	st, body := b.api(http.MethodPost, "approval", map[string]any{"code": code, "approve": true}, nil)
	if st != http.StatusNoContent {
		b.t.Fatalf("owner approve %s: status=%d body=%s", code, st, body)
	}
}

func (b *ownerBrowser) createOrgAndMachineInvite(orgName string) string {
	b.t.Helper()
	if st, body := b.api(http.MethodPost, "orgs", map[string]string{"name": orgName}, nil); st != http.StatusCreated {
		b.t.Fatalf("create org %s: status=%d body=%s", orgName, st, body)
	}
	var inv struct {
		Token string `json:"token"`
	}
	if st, body := b.api(http.MethodPost, "invite?org="+url.QueryEscape(orgName), nil, &inv); st != http.StatusCreated || inv.Token == "" {
		b.t.Fatalf("create machine invite for %s: status=%d body=%s", orgName, st, body)
	}
	return inv.Token
}

func (b *ownerBrowser) followNoRedirect(targetURL string) (*url.URL, int) {
	b.t.Helper()
	cl := &http.Client{
		Jar:     b.client.Jar,
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	cur := targetURL
	for range 8 {
		resp, err := cl.Get(cur)
		if err != nil {
			b.t.Fatalf("GET %s: %v", cur, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := resp.Header.Get("Location")
			u, err := resp.Request.URL.Parse(loc)
			if err != nil {
				b.t.Fatalf("parse redirect %q: %v", loc, err)
			}
			// Stop if redirected outside our loopback server (e.g. linear.app) or back to root dashboard.
			if u.Host != resp.Request.URL.Host || u.Path == "/" {
				return u, resp.StatusCode
			}
			cur = u.String()
			continue
		}
		return resp.Request.URL, resp.StatusCode
	}
	b.t.Fatalf("too many redirects starting from %s", targetURL)
	return nil, 0
}

// ── Real `cdrop` CLI driver + MCP stdio client ──────────────────────────────

type cdropClient struct {
	t          *testing.T
	bins       builtBinaries
	home       string
	membership pool.Membership
	poolClient pool.Client
}

func (s *e2eStack) joinMachine(t *testing.T, inviteOrJoinToken, machineName string, sessionIDs ...string) (*cdropClient, *fakeLocalMachine) {
	t.Helper()
	m, err := pool.Join(context.Background(), nil, s.coreURL, inviteOrJoinToken, machineName)
	if err != nil {
		t.Fatalf("pool.Join(%s): %v", machineName, err)
	}
	home := filepath.Join(t.TempDir(), "cdrop-"+machineName)
	if err := pool.SaveMembership(home, m); err != nil {
		t.Fatalf("SaveMembership(%s): %v", machineName, err)
	}
	var fm *fakeLocalMachine
	if len(sessionIDs) > 0 {
		fm = newFakeLocalMachine(machineName, sessionIDs...)
		dctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go pool.Daemon{Membership: m, Local: fm, ScanEvery: 20 * time.Millisecond}.Run(dctx)
		cl := pool.Client{Membership: m}
		poll(t, 10*time.Second, machineName+" agents online", func() bool {
			list, err := cl.List(context.Background(), pool.Selector{Machine: machineName})
			return err == nil && len(list) >= len(sessionIDs)
		})
	}
	return &cdropClient{
		t:          t,
		bins:       s.bins,
		home:       home,
		membership: m,
		poolClient: pool.Client{Membership: m},
	}, fm
}

func (c *cdropClient) env() []string {
	path := c.bins.stub + string(os.PathListSeparator) + os.Getenv("PATH")
	return append(os.Environ(),
		"CONTEXT_DROP_HOME="+c.home,
		"HOME="+c.home,
		"PATH="+path,
	)
}

func (c *cdropClient) run(args ...string) (string, string, error) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.bins.cdrop, args...)
	cmd.Env = c.env()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

var approvalCodeRE = regexp.MustCompile(`\(code ([A-Z0-9]{4}-[A-Z0-9]{4})\)`)

// runWithOwnerApproval runs the real `cdrop` CLI binary, waits for it to print the console approval
// code on stderr, has owner approve that code via POST /api/approval, and returns stdout/stderr.
func (c *cdropClient) runWithOwnerApproval(owner *ownerBrowser, args ...string) (string, string, string, error) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.bins.cdrop, args...)
	cmd.Env = c.env()
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return "", "", "", err
	}
	if err := cmd.Start(); err != nil {
		return "", "", "", err
	}

	var stderrBuf syncBuffer
	codeCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(io.TeeReader(stderrPipe, &stderrBuf))
		for sc.Scan() {
			if m := approvalCodeRE.FindStringSubmatch(sc.Text()); len(m) == 2 {
				select {
				case codeCh <- m[1]:
				default:
				}
			}
		}
	}()

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	var approvedCode string
	select {
	case code := <-codeCh:
		approvedCode = code
		owner.approveCode(code)
		err = <-waitCh
	case err = <-waitCh:
		// Command finished without asking for approval (or failed before asking).
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		err = errors.New("timed out waiting for cdrop approval prompt")
	}
	return stdout.String(), stderrBuf.String(), approvedCode, err
}

// ── MCP stdio JSON-RPC client driving real `cdrop mcp` ──────────────────────

type mcpClient struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *syncBuffer
	rawOut *syncBuffer
	mu     sync.Mutex
	nextID int
	respCh map[int]chan mcpResp
}

type mcpResp struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *cdropClient) startMCP() *mcpClient {
	c.t.Helper()
	cmd := exec.Command(c.bins.cdrop, "mcp")
	cmd.Env = c.env()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		c.t.Fatalf("mcp stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		c.t.Fatalf("mcp stdout: %v", err)
	}
	stderr := &syncBuffer{}
	rawOut := &syncBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		c.t.Fatalf("start cdrop mcp: %v", err)
	}
	mc := &mcpClient{
		t:      c.t,
		cmd:    cmd,
		stdin:  stdin,
		stderr: stderr,
		rawOut: rawOut,
		respCh: map[int]chan mcpResp{},
	}
	go func() {
		sc := bufio.NewScanner(io.TeeReader(stdout, rawOut))
		sc.Buffer(make([]byte, 1<<20), 16<<20)
		for sc.Scan() {
			var wire struct {
				ID     *int            `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(sc.Bytes(), &wire) != nil || wire.ID == nil {
				continue
			}
			mc.mu.Lock()
			ch := mc.respCh[*wire.ID]
			delete(mc.respCh, *wire.ID)
			mc.mu.Unlock()
			if ch != nil {
				ch <- mcpResp{Result: wire.Result, Error: wire.Error}
			}
		}
	}()
	c.t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if c.t.Failed() && (stderr.String() != "" || rawOut.String() != "") {
			c.t.Logf("=== cdrop mcp stderr ===\n%s\n=== cdrop mcp stdout ===\n%s", stderr.String(), rawOut.String())
		}
	})
	var initOut map[string]any
	if err := mc.call("initialize", map[string]any{"protocolVersion": "2025-06-18"}, &initOut); err != nil {
		c.t.Fatalf("mcp initialize: %v\nstderr=%q\nstdout=%q", err, stderr.String(), rawOut.String())
	}
	return mc
}

func (m *mcpClient) call(method string, params any, out any) error {
	m.mu.Lock()
	m.nextID++
	id := m.nextID
	ch := make(chan mcpResp, 1)
	m.respCh[id] = ch
	reqBytes, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	_, err := fmt.Fprintf(m.stdin, "%s\n", reqBytes)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return fmt.Errorf("mcp error %d: %s", resp.Error.Code, resp.Error.Message)
		}
		if out != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, out)
		}
		return nil
	case <-time.After(20 * time.Second):
		return fmt.Errorf("mcp %s timed out", method)
	}
}

func (m *mcpClient) listTools() []string {
	m.t.Helper()
	var res struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := m.call("tools/list", map[string]any{}, &res); err != nil {
		m.t.Fatalf("mcp tools/list: %v", err)
	}
	names := make([]string, len(res.Tools))
	for i, tool := range res.Tools {
		names[i] = tool.Name
	}
	return names
}

func (m *mcpClient) callTool(name string, args map[string]any) (string, bool) {
	m.t.Helper()
	var res struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := m.call("tools/call", map[string]any{"name": name, "arguments": args}, &res); err != nil {
		m.t.Fatalf("mcp tools/call %s: %v", name, err)
	}
	var text string
	if len(res.Content) > 0 {
		text = res.Content[0].Text
	}
	return text, res.IsError
}
