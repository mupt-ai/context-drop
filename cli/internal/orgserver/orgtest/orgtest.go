// Package orgtest provides reusable org-server test harnesses for extension integration tests.
package orgtest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/modsserver"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/orgserver/logintest"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/tailnet"
)

// Hash returns the SHA-256 hex digest matching orgserver's internal credential hash.
func Hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// FakeMachine is a machine's local agents, as a daemon would report them.
type FakeMachine struct {
	Name         string
	Mu           sync.Mutex
	AgentList    []pool.Agent
	Sent         []pool.LocalSend
	Asked        []pool.LocalAsk
	Entries      []pool.Entry
	WithoutTools bool
	Reads        []pool.ReadOptions
	Confirms     bool
	Taken        map[string][]string
	Answers      string
}

func (f *FakeMachine) TakeIn(session, text string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Taken == nil {
		f.Taken = map[string][]string{}
	}
	f.Taken[session] = append(f.Taken[session], text)
}

func (f *FakeMachine) SentCount() int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return len(f.Sent)
}

func (f *FakeMachine) AskedCount() int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return len(f.Asked)
}

func (f *FakeMachine) Heard(session, text string) []pool.LocalSend {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	var out []pool.LocalSend
	for _, s := range f.Sent {
		if s.ID == session && strings.Contains(s.Text, text) {
			out = append(out, s)
		}
	}
	return out
}

func (f *FakeMachine) Seen(_ context.Context, in pool.LocalSeen) (pool.SeenResult, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if !f.Confirms {
		return pool.SeenResult{}, pool.Errorf("unsupported", "this machine's Context Drop does not support \"seen\"; update it")
	}
	if !slices.ContainsFunc(f.AgentList, func(a pool.Agent) bool { return a.ID == f.Name+"/"+in.ID }) {
		return pool.SeenResult{}, pool.Errorf("not_found", "no live agent %s on this machine", in.ID)
	}
	out := pool.SeenResult{At: make([]int64, len(in.Messages))}
	for i, m := range in.Messages {
		if slices.ContainsFunc(f.Taken[in.ID], func(t string) bool { return strings.Contains(m.Text, t) }) {
			out.At[i] = time.Now().UnixMilli()
		}
	}
	return out, nil
}

func (f *FakeMachine) Ask(_ context.Context, in pool.LocalAsk) (pool.AskResult, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.Asked = append(f.Asked, in)
	return pool.AskResult{ID: f.Name + "/" + in.ID, Answer: "a copy of " + in.ID + " says: " + in.Question}, nil
}

func (f *FakeMachine) Agents(context.Context) ([]pool.Agent, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return append([]pool.Agent(nil), f.AgentList...), nil
}

func (f *FakeMachine) Read(_ context.Context, in pool.LocalRead) (pool.ReadResult, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.Reads = append(f.Reads, in.ReadOptions)
	for _, a := range f.AgentList {
		if a.ID == f.Name+"/"+in.ID {
			entries := []pool.Entry{
				{Type: "user", Text: "fix the tests", Time: "2026-11-17T10:00:00Z"},
				{Type: "compacted", Trigger: "auto", Time: "2026-11-17T11:00:00Z"},
				{Type: "assistant", Text: "tests pass", Time: "2026-11-17T12:00:00Z"},
			}
			if f.Entries != nil {
				entries = f.Entries
			}
			if f.WithoutTools {
				in.Tools = 0
			}
			return pool.Narrow(a, entries, in.ReadOptions), nil
		}
	}
	return pool.ReadResult{}, pool.Errorf("not_found", "no live agent %s on this machine", in.ID)
}

func (f *FakeMachine) Send(_ context.Context, in pool.LocalSend) (pool.SendResult, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if !slices.ContainsFunc(f.AgentList, func(a pool.Agent) bool { return a.ID == f.Name+"/"+in.ID }) {
		return pool.SendResult{}, pool.Errorf("not_found", "no live agent %s on this machine", in.ID)
	}
	f.Sent = append(f.Sent, in)
	if f.Answers != "" {
		now := time.Now().UTC()
		f.Entries = append(f.Entries,
			pool.Entry{Type: "user", Text: in.Text, From: in.From, Time: now.Format(time.RFC3339Nano)},
			pool.Entry{Type: "assistant", Text: f.Answers, Time: now.Add(time.Millisecond).Format(time.RFC3339Nano)})
	}
	res := pool.SendResult{ID: f.Name + "/" + in.ID, Delivered: true, Via: "fake"}
	if f.Confirms {
		res.At = time.Now().UnixMilli()
	}
	return res, nil
}

func Agent(machine, session, cwd, role, root, active string) pool.Agent {
	return pool.Agent{ID: machine + "/" + session, Machine: machine, Kind: "claude", Role: role, Root: root, Status: "idle", Cwd: cwd, LastActive: active}
}

type Org struct {
	T      *testing.T
	Server *orgserver.Server
	Srv    *httptest.Server
	Token  string
	cancel []context.CancelFunc
	Stop   func()
}

func TestStore(t *testing.T) *orgserver.Store {
	t.Helper()
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSealKey("test-token-key")
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func NewOrg(t *testing.T, exts ...extensionapi.Extension) *Org {
	t.Helper()
	store := TestStore(t)
	token, err := store.CreateOrg("acme")
	if err != nil {
		t.Fatal(err)
	}
	o := NewOrgOn(t, store, exts...)
	o.Token = token
	return o
}

func NewOrgOn(t *testing.T, store *orgserver.Store, exts ...extensionapi.Extension) *Org {
	t.Helper()
	return BuiltOn(t, store, "", exts...)
}

func BuiltOn(t *testing.T, store *orgserver.Store, build string, exts ...extensionapi.Extension) *Org {
	t.Helper()
	s := orgserver.New(store, "admin-secret", nil)
	s.Build = build
	s.CallTimeout = 5 * time.Second
	s.Extensions = exts
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	s.PublicURL, s.Loopback, s.HostedScan = srv.URL, srv.URL, 20*time.Millisecond
	ctx, stopServer := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(stopped)
	}()
	o := &Org{T: t, Server: s, Srv: srv}
	var once sync.Once
	o.Stop = func() {
		once.Do(func() {
			for _, c := range o.cancel {
				c()
			}
			stopServer()
			<-stopped
			srv.Close()
		})
	}
	t.Cleanup(o.Stop)
	return o
}

func (o *Org) Join(local *FakeMachine) pool.Client {
	return o.JoinWith(local, pool.AcceptOrg)
}

func (o *Org) JoinWith(local *FakeMachine, accept string) pool.Client {
	o.T.Helper()
	m, err := pool.Join(context.Background(), nil, o.Srv.URL, o.Token, local.Name)
	if err != nil {
		o.T.Fatalf("join %s: %v", local.Name, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	o.cancel = append(o.cancel, cancel)
	d := &pool.Daemon{Membership: m, Local: local, ScanEvery: 20 * time.Millisecond, Accept: accept}
	go func() { _ = d.Run(ctx) }()
	WaitFor(o.T, "machine "+local.Name+" online", func() bool {
		machines, err := (pool.Client{Membership: m}).Machines(context.Background())
		if err != nil {
			return false
		}
		for _, info := range machines {
			if info.Name == local.Name && info.Online {
				return true
			}
		}
		return false
	})
	return pool.Client{Membership: m}
}

func (o *Org) RunMods() {
	o.T.Helper()
	if _, err := exec.LookPath("deno"); err != nil {
		o.T.Skip("deno is not installed")
	}
	rt, err := modsserver.NewRuntime("")
	if err != nil {
		o.T.Fatal(err)
	}
	mdb, err := db.Open(filepath.Join(o.T.TempDir(), "mods.db"))
	if err != nil {
		_ = rt.Close()
		o.T.Fatal(err)
	}
	ms, err := modsserver.OpenStore(mdb)
	if err != nil {
		_ = mdb.Close()
		_ = rt.Close()
		o.T.Fatal(err)
	}
	const secret = "test-mods-secret"
	client, stop, err := modsserver.StartLoopback(ms, rt, o.Srv.URL, secret, 20*time.Second, nil)
	if err != nil {
		_ = mdb.Close()
		_ = rt.Close()
		o.T.Fatal(err)
	}
	o.T.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = stop(ctx)
		_ = mdb.Close()
	})
	o.Server.ModsSecret = secret
	o.Server.Mods = client
}

func WithMods(t *testing.T, exts ...extensionapi.Extension) *Org {
	t.Helper()
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}
	o := NewOrg(t, exts...)
	o.RunMods()
	return o
}

func Deploy(t *testing.T, c pool.Client, source string) (mods.Summary, error) {
	t.Helper()
	var res mods.Summary
	err := c.Post(context.Background(), "mods/deploy", map[string]any{"source": source}, &res)
	return res, err
}

func Call(c pool.Client, name string, input any) (json.RawMessage, error) {
	var out struct {
		Output json.RawMessage `json:"output"`
	}
	err := c.Post(context.Background(), "mods/"+name+"/call", map[string]any{"input": input}, &out)
	return out.Output, err
}

func WaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func Get(t *testing.T, rawURL string) (int, string) {
	t.Helper()
	resp, err := http.Get(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func Post(t *testing.T, c pool.Client, route, approval string, body any) (int, *pool.Error) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, c.Server+"/v1/"+c.Org+"/"+route, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+c.Credential)
	req.Header.Set("Content-Type", "application/json")
	if approval != "" {
		req.Header.Set(pool.ApprovalHeader, approval)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var e struct{ Error *pool.Error }
	_ = json.NewDecoder(resp.Body).Decode(&e)
	return resp.StatusCode, e.Error
}

func Picture(t *testing.T, kind string, w, h int, c color.Color) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	var err error
	switch kind {
	case "jpeg":
		err = jpeg.Encode(&buf, img, nil)
	case "gif":
		err = gif.Encode(&buf, img, nil)
	default:
		err = png.Encode(&buf, img)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// ── Accounts, Browser, Lab, Tailnet ─────────────────────────────────────────

var (
	Ada       = logintest.Person{ID: "1001", Email: "Ada@Example.com", Name: "Ada Lovelace", Verified: true}
	Bob       = logintest.Person{ID: "1002", Email: "bob@example.com", Name: "Bob", Verified: true}
	Mallory   = logintest.Person{ID: "666", Email: "mallory@example.com", Name: "Mallory", Verified: true}
	AdaLaptop = tailnet.Identity{UserID: "101", Login: "ada@example.com", Name: "Ada Lovelace", NodeID: "n-ada-laptop", Node: "ada-laptop"}
	AdaDevbox = tailnet.Identity{UserID: "101", Login: "ada@example.com", Name: "Ada Lovelace", NodeID: "n-ada-devbox", Node: "ada-devbox"}
	BobLaptop = tailnet.Identity{UserID: "102", Login: "bob@example.com", Name: "Bob", NodeID: "n-bob-laptop", Node: "bob-laptop"}
)

type Browser struct {
	T    *testing.T
	Base string
	C    *http.Client
}

func NewBrowser(t *testing.T, base string) *Browser {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	return &Browser{T: t, Base: base, C: &http.Client{Jar: jar}}
}

func (b *Browser) Call(method, route string, sameOrigin bool, body, out any) int {
	b.T.Helper()
	var r io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, b.Base+"/api/"+route, r)
	if err != nil {
		b.T.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if sameOrigin {
		req.Header.Set("X-Context-Drop", "web")
	}
	resp, err := b.C.Do(req)
	if err != nil {
		b.T.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func (b *Browser) Send(method, route string, raw []byte) (int, string) {
	b.T.Helper()
	req, err := http.NewRequest(method, b.Base+"/api/"+route, bytes.NewReader(raw))
	if err != nil {
		b.T.Fatal(err)
	}
	req.Header.Set("X-Context-Drop", "web")
	resp, err := b.C.Do(req)
	if err != nil {
		b.T.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (b *Browser) SignIn(provider, next string) *url.URL {
	b.T.Helper()
	resp, err := b.C.Get(b.Base + "/auth/" + provider + "/start?next=" + url.QueryEscape(next))
	if err != nil {
		b.T.Fatal(err)
	}
	resp.Body.Close()
	return resp.Request.URL
}

type WebMe struct {
	User *orgserver.User `json:"user,omitempty"`
}

func (b *Browser) Me() WebMe {
	b.T.Helper()
	var me WebMe
	if code := b.Call("GET", "me", true, nil, &me); code != http.StatusOK {
		b.T.Fatalf("me: %d", code)
	}
	return me
}

func NewAccounts(t *testing.T, exts ...extensionapi.Extension) (*Org, *logintest.Provider) {
	t.Helper()
	o := NewOrg(t, exts...)
	p := logintest.New()
	t.Cleanup(p.Close)
	google := orgserver.GoogleLogin(p.ClientID, p.ClientSecret)
	google.AuthURL, google.TokenURL, google.UserURL = p.URL+"/google/auth", p.URL+"/google/token", p.URL+"/google/userinfo"
	o.Server.Logins = []*orgserver.Login{orgserver.GitHubLogin(p.ClientID, p.ClientSecret, p.URL, p.URL+"/api"), google}
	return o, p
}

func SignInAs(t *testing.T, o *Org, p *logintest.Provider, who logintest.Person) (*Browser, orgserver.User) {
	t.Helper()
	b := NewBrowser(t, o.Srv.URL)
	p.Seat(who)
	if at := b.SignIn("github", "/"); at.Fragment != "" {
		t.Fatalf("sign-in as %s: %s", who.Email, at)
	}
	me := b.Me()
	if me.User == nil {
		t.Fatalf("sign-in as %s made no session", who.Email)
	}
	return b, *me.User
}

type Daemon struct {
	pool.Client
	Stop func()
}

type Lab struct {
	*Org
	T    *testing.T
	Ada  *Browser
	Bob  *Browser
	Log  *logintest.Provider
	Name string
}

func NewLab(t *testing.T, exts ...extensionapi.Extension) Lab {
	t.Helper()
	o, p := NewAccounts(t, exts...)
	a, _ := SignInAs(t, o, p, Ada)
	b, _ := SignInAs(t, o, p, Bob)
	if code := a.Call("POST", "orgs", true, map[string]string{"name": "lab"}, nil); code != http.StatusCreated {
		t.Fatalf("create lab: %d", code)
	}
	var inv struct{ URL string }
	if code := a.Call("POST", "people/invite?org=lab", true, nil, &inv); code != http.StatusCreated {
		t.Fatalf("people invite: %d", code)
	}
	if code := b.Call("POST", "join/"+path.Base(inv.URL), true, nil, nil); code != http.StatusOK {
		t.Fatalf("Bob joining lab: %d", code)
	}
	return Lab{Org: o, T: t, Ada: a, Bob: b, Log: p, Name: "lab"}
}

type WebState struct {
	Integrations []extensionapi.Summary `json:"integrations"`
}

func (l Lab) State(b *Browser) WebState {
	l.T.Helper()
	var st WebState
	if code := b.Call("GET", "state?org="+l.Name, true, nil, &st); code != http.StatusOK {
		l.T.Fatalf("state: %d", code)
	}
	return st
}

func (l Lab) Invite(b *Browser) string {
	l.T.Helper()
	var inv struct{ Token string }
	if code := b.Call("POST", "invite?org="+l.Name, true, nil, &inv); code != http.StatusCreated {
		l.T.Fatalf("invite: %d", code)
	}
	return inv.Token
}

func (l Lab) Add(token string, local *FakeMachine, accept string) Daemon {
	l.T.Helper()
	m, err := pool.Join(context.Background(), nil, l.Srv.URL, token, local.Name)
	if err != nil {
		l.T.Fatalf("join %s: %v", local.Name, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	l.T.Cleanup(cancel)
	d := &pool.Daemon{Membership: m, Local: local, ScanEvery: 20 * time.Millisecond, Accept: accept}
	go func() { _ = d.Run(ctx) }()
	WaitFor(l.T, "machine "+local.Name+" online", func() bool {
		machines, err := (pool.Client{Membership: m}).Machines(context.Background())
		if err != nil {
			return false
		}
		for _, info := range machines {
			if info.Name == local.Name && info.Online {
				return true
			}
		}
		return false
	})
	return Daemon{Client: pool.Client{Membership: m}, Stop: cancel}
}

func Logged(t *testing.T, b *Browser, org, event string) []string {
	t.Helper()
	var page struct {
		Events []orgserver.Event `json:"events"`
	}
	if code := b.Call("GET", "activity?org="+org, true, nil, &page); code != http.StatusOK {
		t.Fatalf("activity: %d", code)
	}
	var out []string
	for _, e := range page.Events {
		if event == "" || e.Event == event {
			out = append(out, e.Event+" | "+e.Actor+" | "+e.Target+" | "+e.Detail)
		}
	}
	return out
}

func Integration(t *testing.T, b *Browser, org, name string) extensionapi.Summary {
	t.Helper()
	var st struct {
		Integrations []extensionapi.Summary `json:"integrations"`
	}
	if code := b.Call("GET", "state?org="+org, true, nil, &st); code != http.StatusOK {
		t.Fatalf("state of %s: %d", org, code)
	}
	for _, i := range st.Integrations {
		if i.Name == name {
			return i
		}
	}
	t.Fatalf("%s has no %s connection: %+v", org, name, st.Integrations)
	return extensionapi.Summary{}
}

func ClickConnect(t *testing.T, b *Browser, org, name string) (int, *url.URL) {
	t.Helper()
	var out struct{ URL string }
	code := b.Call("POST", "connections/"+name+"/connect?org="+org, true, nil, &out)
	u, _ := url.Parse(out.URL)
	return code, u
}

func ProviderReturns(t *testing.T, b *Browser, callback string, query url.Values) *url.URL {
	t.Helper()
	resp, err := b.C.Get(callback + "?" + query.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.Request.URL
}

func Upload(t *testing.T, b *Browser, route, contentType string, body []byte) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, b.Base+"/api/"+route, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Context-Drop", "web")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := b.C.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func Fetch(t *testing.T, b *Browser, path string) (int, string, []byte) {
	t.Helper()
	resp, err := b.C.Get(b.Base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), raw
}

// ConsoleAgent is a persistent agent as the console's page gets it.
type ConsoleAgent struct {
	persistent.Status
	CanEdit    bool                       `json:"can_edit"`
	CanRemove  bool                       `json:"can_remove"`
	CanMessage bool                       `json:"can_message"`
	Sources    []extensionapi.AgentSource `json:"sources"`
	Photo      string                     `json:"photo"`
}

func ConsoleAgents(t *testing.T, b *Browser) map[string]ConsoleAgent {
	t.Helper()
	var page struct {
		Agents []ConsoleAgent `json:"agents"`
	}
	if code := b.Call("GET", "agents?org=lab", true, nil, &page); code != http.StatusOK {
		t.Fatalf("console agents: %d", code)
	}
	out := make(map[string]ConsoleAgent, len(page.Agents))
	for _, a := range page.Agents {
		out[a.Name] = a
	}
	return out
}

func Asking(t *testing.T, c pool.Client, run func(pool.Client) error) (pool.Approval, <-chan error) {
	t.Helper()
	asked := make(chan pool.Approval, 1)
	done := make(chan error, 1)
	c.AskOwner = func(_ string, a pool.Approval) {
		select {
		case asked <- a:
		default:
		}
	}
	go func() { done <- run(c) }()
	select {
	case a := <-asked:
		return a, done
	case err := <-done:
		t.Fatalf("ended before asking an owner: %v", err)
		return pool.Approval{}, done
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for approval request")
		return pool.Approval{}, done
	}
}

func Decide(b *Browser, a pool.Approval, approve bool) int {
	return b.Call("POST", "approval", true, map[string]any{"code": a.Code, "approve": approve}, nil)
}

func Finished(t *testing.T, what string, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

func Said(t *testing.T, c pool.Client, agent, prefix string) string {
	t.Helper()
	var got string
	WaitFor(t, "the persistent agent's "+prefix, func() bool {
		res, err := c.Read(context.Background(), agent, pool.ReadOptions{})
		if err != nil {
			return false
		}
		for _, e := range res.Entries {
			if strings.Contains(e.Text, prefix) && !strings.HasPrefix(e.Text, "handled: ") {
				got = e.Text
			}
		}
		return got != ""
	})
	return got
}

// ── Tailnet Harness ─────────────────────────────────────────────────────────

const deviceHeader = "X-Test-Tailnet-Device"

type FakeTailnet struct {
	*Org
	mu      sync.Mutex
	devices map[string]tailnet.Identity
}

type fromDevice struct{ name string }

func (d fromDevice) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(deviceHeader, d.name)
	return http.DefaultTransport.RoundTrip(r)
}

func NewTailnet(t *testing.T, exts ...extensionapi.Extension) *FakeTailnet {
	t.Helper()
	store := TestStore(t)
	s := orgserver.New(store, "admin-secret", nil)
	s.CallTimeout = 5 * time.Second
	s.Tailnet = true
	s.Extensions = exts
	f := &FakeTailnet{devices: map[string]tailnet.Identity{}}
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.Header.Get(deviceHeader)
		if name == "" {
			mux.ServeHTTP(w, r)
			return
		}
		f.mu.Lock()
		id, ok := f.devices[name]
		f.mu.Unlock()
		if !ok {
			http.Error(w, "unknown device", http.StatusForbidden)
			return
		}
		again := func(context.Context) (tailnet.Identity, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if cur, ok := f.devices[name]; ok {
				return cur, nil
			}
			return tailnet.Identity{}, tailnet.ErrGone
		}
		mux.ServeHTTP(w, r.WithContext(tailnet.With(r.Context(), id, again)))
	}))
	f.Org = &Org{T: t, Server: s, Srv: srv}
	s.PublicURL, s.Loopback, s.HostedScan = srv.URL, srv.URL, 20*time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	go s.Run(ctx)
	t.Cleanup(func() { srv.Close(); stop() })
	for _, id := range []tailnet.Identity{AdaLaptop, AdaDevbox, BobLaptop} {
		f.devices[id.Node] = id
	}
	return f
}

func (f *FakeTailnet) Console(id tailnet.Identity) *Browser {
	f.T.Helper()
	b := NewBrowser(f.T, f.Srv.URL)
	b.C.Transport = fromDevice{id.Node}
	return b
}

func (f *FakeTailnet) Start(id tailnet.Identity, org, machine string) pool.Client {
	f.T.Helper()
	b := f.Console(id)
	raw, _ := json.Marshal(map[string]string{"org": org, "machine": machine})
	req, _ := http.NewRequest(http.MethodPost, f.Srv.URL+"/v1/signup", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.C.Do(req)
	if err != nil {
		f.T.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		f.T.Fatalf("%s starting %s: %d %s", id.Node, org, resp.StatusCode, body)
	}
	var m pool.JoinResponse
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return pool.Client{Membership: pool.Membership{Server: f.Srv.URL, Org: m.Org, Machine: m.Machine, Credential: m.Credential}}
}

func (f *FakeTailnet) Logged(b *Browser, org, event, actor, target string) bool {
	want := fmt.Sprintf("%s | %s | %s", event, actor, target)
	for _, line := range Logged(f.T, b, org, event) {
		if strings.HasPrefix(line, want) {
			return true
		}
	}
	return false
}
