package orgserver

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"path"
	"regexp"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

func TestAnyoneStartsAnOrgWhenSignupIsOpen(t *testing.T) {
	o := newOrg(t)
	ctx := context.Background()
	if _, err := agentapi.Signup(ctx, nil, o.srv.URL, "beta", "laptop", ""); err == nil || !strings.Contains(err.Error(), "admin token") {
		t.Fatalf("closed sign-up without the admin token: %v", err)
	}
	if _, err := agentapi.Signup(ctx, nil, o.srv.URL, "beta", "laptop", "admin-secret"); err != nil {
		t.Fatalf("sign-up with the admin token: %v", err)
	}

	o.server.OpenSignup = true
	m, err := agentapi.Signup(ctx, nil, o.srv.URL, "gamma", "laptop", "")
	if err != nil {
		t.Fatal(err)
	}
	// The first machine is a member at once.
	if _, err := (agentapi.Client{Membership: m}).List(ctx, agentapi.Selector{}); err != nil {
		t.Fatalf("the founding machine is not a member: %v", err)
	}
	if _, err := agentapi.Signup(ctx, nil, o.srv.URL, "gamma", "other", ""); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("taking a used name: %v", err)
	}
	// Each address gets a few an hour.
	var last error
	for i := 0; i < signupLimit && last == nil; i++ {
		_, last = agentapi.Signup(ctx, nil, o.srv.URL, "org-"+string(rune('a'+i)), "laptop", "")
	}
	if last == nil || !strings.Contains(last.Error(), "too many new orgs") {
		t.Fatalf("sign-ups were not limited: %v", last)
	}
}

func TestAMachineInviteAdmitsOneMachineForADay(t *testing.T) {
	o := newOrg(t)
	ctx := context.Background()
	laptop := o.join(&fakeMachine{name: "laptop"})

	first, err := laptop.Invite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := laptop.Invite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if first.Command != "cdrop join --server "+o.srv.URL+" "+first.Token || time.Until(first.Expires) > 24*time.Hour || time.Until(first.Expires) < 23*time.Hour {
		t.Fatalf("invite = %+v", first)
	}
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, first.Token, "devbox"); err != nil {
		t.Fatalf("join with the first invite: %v", err)
	}
	// Used once, it is spent; a newer invite still works.
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, first.Token, "ci"); err == nil || !strings.Contains(err.Error(), "this invite was already used") {
		t.Fatalf("a second machine with the same invite: %v", err)
	}
	// A join that fails, such as under a taken name, does not spend it.
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, second.Token, "devbox"); code(err) != "exists" {
		t.Fatalf("join under a taken name: %v", err)
	}
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, second.Token, "server"); err != nil {
		t.Fatalf("join with the second invite after a failed try: %v", err)
	}
	// The org's own join token still works too.
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, o.token, "old-way"); err != nil {
		t.Fatalf("join with the org token: %v", err)
	}
	late, err := laptop.Invite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.server.store.db.Exec(`UPDATE invites SET expires = ?`, time.Now().Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, late.Token, "late"); err == nil || !strings.Contains(err.Error(), "this invite expired; ask") {
		t.Fatalf("join with an expired invite: %v", err)
	}
	// The sweep keeps it a week, so it can say so; after that it is unknown.
	if err := o.server.store.Sweep(); err != nil {
		t.Fatal(err)
	}
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, late.Token, "late"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("join with an expired invite after a sweep: %v", err)
	}
	if _, err := o.server.store.db.Exec(`UPDATE invites SET expires = ?`, time.Now().Add(-inviteKept-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := o.server.store.Sweep(); err != nil {
		t.Fatal(err)
	}
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, late.Token, "late"); code(err) != "not_found" {
		t.Fatalf("join with an invite past the sweep: %v", err)
	}
}

// browser is a dashboard visitor: a cookie jar, and the header the page sends.
type browser struct {
	t    *testing.T
	base string
	c    *http.Client
}

func newBrowser(t *testing.T, base string) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: t, base: base, c: &http.Client{Jar: jar}}
}

func (b *browser) call(method, path string, header bool, in, out any) int {
	b.t.Helper()
	var body bytes.Buffer
	if in != nil {
		json.NewEncoder(&body).Encode(in)
	}
	req, _ := http.NewRequest(method, b.base+"/api/"+path, &body)
	if header {
		req.Header.Set("X-Context-Drop", "web")
	}
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func TestTheDashboardSignsInFromAMachine(t *testing.T) {
	o := newOrg(t)
	ctx := context.Background()
	machine := &fakeMachine{name: "laptop", agents: []agentapi.Agent{agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z")}}
	laptop := o.join(machine)
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, o.token, "devbox"); err != nil {
		t.Fatal(err)
	}

	link, err := laptop.WebLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tok := strings.TrimPrefix(link, o.srv.URL+"/#login=")
	b := newBrowser(t, o.srv.URL)
	if code := b.call("POST", "session", false, map[string]string{"token": tok}, nil); code != http.StatusForbidden {
		t.Fatalf("sign-in without the dashboard header: %d", code)
	}
	if code := b.call("POST", "session", true, map[string]string{"token": tok}, nil); code != http.StatusOK {
		t.Fatalf("sign-in: %d", code)
	}
	if code := newBrowser(t, o.srv.URL).call("POST", "session", true, map[string]string{"token": tok}, nil); code != http.StatusUnauthorized {
		t.Fatalf("the sign-in link worked twice: %d", code)
	}

	var st webState
	waitFor(t, "the dashboard to show laptop's agent", func() bool {
		b.call("GET", "state", true, nil, &st)
		return len(st.Agents) == 1
	})
	if st.Org != "acme" || st.Machine != "laptop" || len(st.Machines) != 2 || !st.Machines[1].Online || st.Machines[1].Agents != 1 || st.Machines[0].Online {
		t.Fatalf("state = %+v", st)
	}
	// A new machine installs the CLI from this server, not from contextdrop.dev.
	if st.InstallCommand != "curl -fsSL "+o.srv.URL+"/install.sh | bash" {
		t.Fatalf("install command = %q", st.InstallCommand)
	}
	// A busy agent's transcript reaches the dashboard as `read` prints it: the last few tool calls of a
	// run, counting the rest, and a compaction without its long summary.
	busy := []agentapi.Entry{
		{Type: "compacted", Trigger: "auto", Summary: strings.Repeat("summary ", 4000), Time: "2026-11-17T10:00:00Z"},
		{Type: "user", Text: "run the tests", Time: "2026-11-17T10:01:00Z"},
	}
	for i := range 10 {
		busy = append(busy, agentapi.Entry{Type: "tool", Name: "Bash", Input: fmt.Sprintf("go test ./pkg%d", i), Time: fmt.Sprintf("2026-11-17T10:%02d:00Z", 2+i)})
	}
	machine.mu.Lock()
	machine.entries = busy
	machine.mu.Unlock()
	var read agentapi.ReadResult
	if code := b.call("POST", "read", true, map[string]any{"id": "laptop/cc-00000001"}, &read); code != http.StatusOK {
		t.Fatalf("read: %d", code)
	}
	got := read.Entries
	if len(got) != 2+agentapi.ToolsShown || got[0].Type != "compacted" || got[0].Summary != "" || got[2].Earlier != 10-agentapi.ToolsShown || got[2].Since != "2026-11-17T10:02:00Z" ||
		got[2].Input != fmt.Sprintf("go test ./pkg%d", 10-agentapi.ToolsShown) || got[3].Earlier != 0 {
		t.Fatalf("read a busy agent: %+v", got)
	}
	var inv agentapi.Invite
	if code := b.call("POST", "invite", true, nil, &inv); code != http.StatusCreated || !strings.HasPrefix(inv.Token, "cdi_") {
		t.Fatalf("invite: %d %+v", code, inv)
	}
	// Without the header the cookie alone does nothing, so another site can't act through it.
	if code := b.call("POST", "invite", false, nil, nil); code != http.StatusForbidden {
		t.Fatalf("invite without the header: %d", code)
	}

	// The session speaks for laptop only while laptop is in the org.
	if err := laptop.Leave(ctx); err != nil {
		t.Fatal(err)
	}
	if code := b.call("GET", "state", true, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("state after the machine left: %d", code)
	}
	// A refused call never lets the next one through.
	if code := newBrowser(t, o.srv.URL).call("GET", "state", true, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("state with no session after a refused call: %d", code)
	}
	// Nor does it come back for a new machine that takes the same name.
	if _, err := agentapi.Join(ctx, nil, o.srv.URL, o.token, "laptop"); err != nil {
		t.Fatal(err)
	}
	if code := b.call("GET", "state", true, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("state after another machine took the name: %d", code)
	}
}

// The page is static files behind a policy that allows only its own origin, so every file it names
// must be one the server serves and the policy lets load.
func TestTheDashboardServesEveryFileItsPageUses(t *testing.T) {
	o := newOrg(t)
	get := func(path string) (*http.Response, string) {
		t.Helper()
		resp, err := http.Get(o.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d", path, resp.StatusCode)
		}
		return resp, string(body)
	}
	page, html := get("/")
	// Every screen is the same page.
	for _, screen := range []string{"/new", "/device?code=ABCD-EFGH", "/approve?code=ABCD-EFGH", "/join/cdv_x"} {
		if _, same := get(screen); same != html {
			t.Errorf("%s is not the dashboard's page", screen)
		}
	}
	worker, _ := get("/console/mods/mod-highlight.js")
	if strings.Contains(page.Header.Get("Content-Security-Policy"), "wasm-unsafe-eval") ||
		!strings.Contains(worker.Header.Get("Content-Security-Policy"), "script-src 'wasm-unsafe-eval'") {
		t.Error("only the mod syntax worker should allow WebAssembly")
	}
	// Each file is read for the files it names in turn: by their address, or, for a script's imports,
	// by their place beside it.
	named := regexp.MustCompile(`["(](/(?:console|home|shared)/[a-z0-9./-]+\.(?:css|js|svg|png|webmanifest|woff2))[")]| from "([a-z0-9./-]+\.js)"`)
	types := map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml", ".woff2": "font/woff2", ".png": "image/png", ".webmanifest": "application/manifest+json"}
	served := map[string]bool{}
	var follow func(from, text string)
	follow = func(from, text string) {
		for _, m := range named.FindAllStringSubmatch(text, -1) {
			ref := m[1]
			if m[2] != "" {
				ref = path.Join(path.Dir(from), m[2])
			}
			if served[ref] {
				continue
			}
			served[ref] = true
			resp, body := get(ref)
			if got := resp.Header.Get("Content-Type"); got != types[path.Ext(ref)] {
				t.Errorf("%s is served as %q", ref, got)
			}
			follow(ref, body)
		}
	}
	follow("/", html)
	for _, ref := range []string{"/shared/fonts/geist.woff2", "/shared/dom.js", "/console/hires/hires.js", "/console/mods/mod-highlight.js", "/console/app.webmanifest", "/shared/mark.png"} {
		if !served[ref] {
			t.Errorf("the page does not lead to %s", ref)
		}
	}
	if csp := page.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "font-src 'self'") || !strings.Contains(csp, "manifest-src 'self'") || !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("the page's policy does not allow just its own files: %s", csp)
	}
	if resp, err := http.Get(o.srv.URL + "/shared/fonts/..%2Fdom.js"); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Errorf("a path out of the fonts folder: %v %v", resp, err)
	}
}

func TestDashboardFilesAreCompressedForABrowserThatTakesGzip(t *testing.T) {
	o := newOrg(t)
	get := func(accept string) (string, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, o.srv.URL+"/console/console.css", nil)
		if err != nil {
			t.Fatal(err)
		}
		// Naming an encoding stops Go's client from asking for gzip and unpacking it itself.
		req.Header.Set("Accept-Encoding", accept)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.Header.Get("Content-Encoding"), body
	}
	plainAs, plain := get("identity")
	refusedAs, _ := get("gzip;q=0")
	packedAs, packed := get("br, gzip")
	if plainAs != "" || refusedAs != "" || packedAs != "gzip" {
		t.Fatalf("encodings: identity %q, refused %q, taken %q", plainAs, refusedAs, packedAs)
	}
	z, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		t.Fatal(err)
	}
	if unpacked, err := io.ReadAll(z); err != nil || !bytes.Equal(unpacked, plain) || len(packed) >= len(plain)/2 {
		t.Fatalf("unpacked %d of %d bytes from %d: %v", len(unpacked), len(plain), len(packed), err)
	}
}
