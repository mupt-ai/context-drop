package cli

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"contextdrop.dev/context-drop/internal/pool"
)

// A server in a tailnet, as the CLI sees it: whoami and join as pool/tailnet.go describes them, and
// sign-up with no admin token. It stands in until the real handlers land.
type tailnetServer struct {
	who     pool.TailnetWho
	mu      sync.Mutex
	joins   []pool.TailnetJoin
	signups []string
}

const tailnetOrigin = "https://context-drop.tail-test.ts.net"

// onTailnet puts this machine on a tailnet with a Context Drop server on it: `tailscale status` lists
// the server as a peer, and its name reaches the stand-in.
func onTailnet(t *testing.T, who pool.TailnetWho) *tailnetServer {
	t.Helper()
	ts := &tailnetServer{who: who}
	ts.who.Server = tailnetOrigin
	srv := httptest.NewTLSServer(ts)
	t.Cleanup(srv.Close)

	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	tr := old.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "context-drop.tail-test.ts.net:443" {
			addr = srv.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	http.DefaultTransport = tr

	tailscale(t, `{"BackendState":"Running","MagicDNSSuffix":"tail-test.ts.net","Peer":{"nodekey:1":{"HostName":"context-drop","DNSName":"context-drop.tail-test.ts.net."}}}`, 0)
	return ts
}

// tailscale puts a `tailscale` on the machine whose `status --json` prints out and exits with code.
func tailscale(t *testing.T, out string, code int) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "tailscale")
	script := "#!/bin/sh\ncat <<'EOF'\n" + out + "\nEOF\nexit " + string(rune('0'+code)) + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	found := lookPath
	lookPath = func(name string) (string, error) {
		if name == "tailscale" {
			return bin, nil
		}
		return found(name)
	}
}

func (ts *tailnetServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, code string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": pool.Error{Code: code, Message: code}})
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/tailnet/whoami":
		_ = json.NewEncoder(w).Encode(ts.who)
	case "POST /v1/tailnet/join":
		var in pool.TailnetJoin
		_ = json.NewDecoder(r.Body).Decode(&in)
		var ids []string
		for _, o := range ts.who.Orgs {
			ids = append(ids, o.ID)
		}
		switch {
		case in.Org == "" && len(ids) == 0:
			fail(http.StatusForbidden, "no_org")
			return
		case in.Org == "" && len(ids) > 1:
			fail(http.StatusConflict, "choose_org")
			return
		case in.Org == "":
			in.Org = ids[0]
		case !slices.Contains(ids, in.Org):
			fail(http.StatusForbidden, "forbidden")
			return
		}
		ts.joins = append(ts.joins, in)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(pool.JoinResponse{Org: in.Org, Machine: in.Machine, Credential: "cdm_test"})
	case "POST /v1/signup":
		var in struct{ Org, Machine string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if !ts.who.CanCreate || r.Header.Get("Authorization") != "" {
			fail(http.StatusForbidden, "forbidden")
			return
		}
		ts.signups = append(ts.signups, in.Org)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(pool.JoinResponse{Org: in.Org, Machine: in.Machine, Credential: "cdm_test"})
	default:
		http.NotFound(w, r)
	}
}

func alice(orgs ...string) pool.TailnetWho {
	who := pool.TailnetWho{Login: "alice@acme.com", Node: "alice-mbp"}
	for _, o := range orgs {
		who.Orgs = append(who.Orgs, pool.TailnetOrg{ID: o, Role: "member"})
	}
	return who
}

func TestSetupFindsTheServerOnTheTailnetAndJoinsAsThisDevice(t *testing.T) {
	newFakeMachine(t, "darwin")
	ts := onTailnet(t, alice("acme"))
	stdout, stderr, err := executeRoot(t, "setup", "--name", "laptop", "--no-daemon", "--json")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "Found Context Drop on your tailnet: "+tailnetOrigin+", signed in as alice@acme.com") {
		t.Errorf("setup did not say where it found the server:\n%s", stderr)
	}
	// No approval to wait for: the only line is the result.
	var events []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("not one JSON object a line: %q", line)
		}
		events = append(events, e)
	}
	if len(events) != 1 || events[0]["event"] != "done" || events[0]["org"] != "acme" || events[0]["server"] != tailnetOrigin {
		t.Errorf("--json printed %v", events)
	}
	if m, isJoined, _ := joined(); !isJoined || m.Server != tailnetOrigin || m.Org != "acme" || m.Machine != "laptop" {
		t.Errorf("joined = %+v, %v", m, isJoined)
	}
	if len(ts.joins) != 1 || ts.joins[0].Machine != "laptop" || ts.joins[0].OS == "" {
		t.Errorf("the server was asked to join %+v", ts.joins)
	}
}

func TestSetupOnATailnetWithSeveralOrgsJoinsTheOneNamed(t *testing.T) {
	newFakeMachine(t, "darwin")
	ts := onTailnet(t, alice("acme", "labs"))
	_, _, err := executeRoot(t, "setup", "--name", "laptop", "--no-daemon", "--yes")
	if err == nil || !strings.Contains(err.Error(), "alice@acme.com can join acme, labs") || !strings.Contains(err.Error(), "--org acme") {
		t.Fatalf("with no org named: %v", err)
	}
	if _, isJoined, _ := joined(); isJoined || len(ts.joins) != 0 {
		t.Fatalf("joined an org nobody picked: %+v", ts.joins)
	}
	if _, stderr, err := executeRoot(t, "join", "--org", "labs", "--name", "laptop", "--no-daemon"); err != nil {
		t.Fatalf("join --org labs: %v\n%s", err, stderr)
	}
	if m, _, _ := joined(); m.Org != "labs" {
		t.Errorf("joined %q, want labs", m.Org)
	}
}

func TestSetupOnATailnetWithNoOrgSaysHowToStartOne(t *testing.T) {
	newFakeMachine(t, "darwin")
	who := alice()
	who.CanCreate = true
	ts := onTailnet(t, who)
	_, _, err := executeRoot(t, "setup", "--name", "laptop", "--no-daemon", "--yes")
	if err == nil || !strings.Contains(err.Error(), "context-drop init ORG --server "+tailnetOrigin) {
		t.Fatalf("setup: %v", err)
	}
	// What it says to run works, without the server's admin token, and so does leaving --server off.
	if _, stderr, err := executeRoot(t, "init", "acme", "--name", "laptop", "--no-daemon"); err != nil {
		t.Fatalf("init: %v\n%s", err, stderr)
	}
	if m, _, _ := joined(); m.Server != tailnetOrigin || m.Org != "acme" || !slices.Equal(ts.signups, []string{"acme"}) {
		t.Errorf("joined %+v; signups %v", m, ts.signups)
	}
}

func TestSetupPagesOnATailnetPickTheOrgAndAskForNoApproval(t *testing.T) {
	newFakeMachine(t, "darwin")
	ts := onTailnet(t, alice("acme", "labs"))
	_, screen, err := atTerminal(t, []press{
		{pageWelcome, enter},
		{"Use Your Tailnet", enter}, // the first choice, which says who the tailnet signs in
		{"Which Org?", down + enter},
		{pageName, ctrlU + "laptop" + enter},
		{pageNoChange, enter},
		{pageDone, enter},
	}, "setup", "--no-daemon")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	if !strings.Contains(screen, "Found context-drop.tail-test.ts.net on your tailnet") || !strings.Contains(screen, "as alice@acme.com") {
		t.Errorf("the pages did not say where the server is and who it signs in:\n%s", screen)
	}
	if strings.Contains(screen, "Approve This Machine") {
		t.Errorf("asked for an approval in the browser:\n%s", screen)
	}
	if m, _, _ := joined(); m.Org != "labs" || len(ts.joins) != 1 {
		t.Errorf("joined %+v; the server was asked %+v", m, ts.joins)
	}
}

func TestSetupKeepsItsDefaultServerUnlessTheTailnetHasOne(t *testing.T) {
	elsewhere := httptest.NewServer(http.NotFoundHandler()) // a server that is in no tailnet, like every one today
	t.Cleanup(elsewhere.Close)
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
		args  []string
	}{
		{"tailscale is broken", func(t *testing.T) { tailscale(t, "unexpected end of JSON input", 1) }, nil},
		{"tailscale runs but no server is on the tailnet", func(t *testing.T) {
			tailscale(t, `{"BackendState":"Running","Peer":{"nodekey:1":{"DNSName":"build-box.tail-test.ts.net."}}}`, 0)
		}, nil},
		{"--server names another", func(t *testing.T) { onTailnet(t, alice("acme")) }, []string{"--server", elsewhere.URL}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newFakeMachine(t, "darwin")
			tc.setup(t)
			_, stderr, err := executeRoot(t, append([]string{"setup", "--name", "laptop", "--no-daemon", "--yes"}, tc.args...)...)
			// Not told how to join, it stops where it always has: nothing about Tailscale, nothing joined.
			if err == nil || !strings.Contains(err.Error(), "this machine is not in an org yet") || strings.Contains(stderr, "tailnet") {
				t.Fatalf("setup: %v\n%s", err, stderr)
			}
			if !strings.Contains(err.Error(), "--server "+elsewhere.URL) && tc.args != nil {
				t.Errorf("the command it prints dropped --server: %v", err)
			}
		})
	}
}
