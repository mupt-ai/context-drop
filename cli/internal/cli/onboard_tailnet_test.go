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
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/tailnet"
)

// Setup on a tailnet, against the real server running in tailnet mode. The tailnet is stood in for
// at the two places the CLI meets it: `tailscale status`, which lists the server as a peer, and the
// connection, which the tailnet says comes from the device the test is on.

const (
	tailnetName   = "context-drop.tail-test.ts.net"
	tailnetOrigin = "https://" + tailnetName
)

var (
	adaLaptop = tailnet.Identity{UserID: "101", Login: "ada@example.com", Name: "Ada", NodeID: "n-laptop", Node: "ada-laptop"}
	adaDevbox = tailnet.Identity{UserID: "101", Login: "ada@example.com", Name: "Ada", NodeID: "n-devbox", Node: "ada-devbox"}
	adaMini   = tailnet.Identity{UserID: "101", Login: "ada@example.com", Name: "Ada", NodeID: "n-mini", Node: "ada-mini"}
)

// tailnetServer is the org server inside a tailnet, and the device the machine under test is.
type tailnetServer struct {
	mu     sync.Mutex
	device tailnet.Identity
}

// machine is a new machine that is device id on the tailnet, where `tailscale status` lists the server.
func (ts *tailnetServer) machine(t *testing.T, id tailnet.Identity) {
	t.Helper()
	newFakeMachine(t, "darwin")
	ts.mu.Lock()
	ts.device = id
	ts.mu.Unlock()
	tailscale(t, `{"BackendState":"Running","MagicDNSSuffix":"tail-test.ts.net","Peer":{"nodekey:1":{"HostName":"context-drop","DNSName":"`+tailnetName+`."}}}`, 0)
}

// onTailnet starts a Context Drop server inside a tailnet, with no machine on it yet.
func onTailnet(t *testing.T) *tailnetServer {
	t.Helper()
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	s := orgserver.New(store, "", nil)
	s.Tailnet, s.PublicURL = true, tailnetOrigin
	mux := http.NewServeMux()
	s.Register(mux)
	ts := &tailnetServer{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.mu.Lock()
		id := ts.device
		ts.mu.Unlock()
		mux.ServeHTTP(w, r.WithContext(tailnet.With(r.Context(), id, nil)))
	}))
	ctx, stop := context.WithCancel(context.Background())
	go s.Run(ctx)
	t.Cleanup(func() { srv.Close(); stop() })

	// The server's tailnet name reaches it, with the certificate the tailnet would give it.
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	tr := old.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == tailnetName+":443" {
			addr = srv.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	http.DefaultTransport = tr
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

func TestSetupOnATailnetStartsAnOrgThenJoinsItFromAnotherDevice(t *testing.T) {
	ts := onTailnet(t)
	ts.machine(t, adaLaptop)

	// Ada is in no org yet: setup says how to start one, and that works with no admin token and no --server.
	_, _, err := executeRoot(t, "setup", "--name", "laptop", "--no-daemon", "--yes")
	if err == nil || !strings.Contains(err.Error(), "context-drop init ORG --server "+tailnetOrigin) {
		t.Fatalf("setup with no org: %v", err)
	}
	if _, stderr, err := executeRoot(t, "init", "acme", "--name", "laptop", "--no-daemon"); err != nil {
		t.Fatalf("init: %v\n%s", err, stderr)
	}
	if m, _, _ := joined(); m.Server != tailnetOrigin || m.Org != "acme" {
		t.Errorf("joined %+v", m)
	}
	// Machines join by their device here, so there is no invite to make; it says what to run instead.
	_, _, err = executeRoot(t, "invite")
	if err == nil || !strings.Contains(err.Error(), "context-drop join --server "+tailnetOrigin) {
		t.Errorf("invite: %v", err)
	}

	// Ada's other device joins her org by itself: no invite, no approval, and --json has only the result.
	ts.machine(t, adaDevbox)
	stdout, stderr, err := executeRoot(t, "setup", "--name", "devbox", "--no-daemon", "--json")
	if err != nil {
		t.Fatalf("setup on the devbox: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "Found Context Drop on your tailnet: "+tailnetOrigin+", signed in as ada@example.com") {
		t.Errorf("setup did not say where it found the server:\n%s", stderr)
	}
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
	if m, _, _ := joined(); m.Server != tailnetOrigin || m.Org != "acme" || m.Machine != "devbox" {
		t.Errorf("the devbox joined %+v", m)
	}
}

func TestSetupOnATailnetWhereYouCanJoinSeveralOrgsAsksWhich(t *testing.T) {
	ts := onTailnet(t)
	for _, start := range []struct {
		org string
		id  tailnet.Identity
	}{{"acme", adaLaptop}, {"labs", adaDevbox}} {
		ts.machine(t, start.id)
		if _, stderr, err := executeRoot(t, "init", start.org, "--name", start.id.Node, "--no-daemon"); err != nil {
			t.Fatalf("init %s: %v\n%s", start.org, err, stderr)
		}
	}

	// From a third device, a script has to name the org; it is told which it can join.
	ts.machine(t, adaMini)
	_, _, err := executeRoot(t, "setup", "--name", "mini", "--no-daemon", "--yes")
	if err == nil || !strings.Contains(err.Error(), "ada@example.com can join acme, labs") || !strings.Contains(err.Error(), "--org acme") {
		t.Fatalf("with no org named: %v", err)
	}
	_, _, err = executeRoot(t, "setup", "--org", "nope", "--name", "mini", "--no-daemon", "--yes")
	if err == nil || !strings.Contains(err.Error(), "cannot join nope") || !strings.Contains(err.Error(), "it can join acme, labs") {
		t.Fatalf("with an org it cannot join: %v", err)
	}
	if _, isJoined, _ := joined(); isJoined {
		t.Fatal("joined an org nobody picked")
	}
	// At a terminal it asks, and nothing asks for an approval in a browser.
	_, screen, err := atTerminal(t, []press{
		{pageWelcome, enter},
		{"Use Your Tailnet", enter}, // the first choice, which says who the tailnet signs in
		{"Which Org?", down + enter},
		{pageName, ctrlU + "mini" + enter},
		{pageNoChange, enter},
		{pageDone, enter},
	}, "setup", "--no-daemon")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, screen)
	}
	if !strings.Contains(screen, "Found "+tailnetName+" on your tailnet") || !strings.Contains(screen, "as ada@example.com") || strings.Contains(screen, "Approve This Machine") {
		t.Errorf("the pages:\n%s", screen)
	}
	if m, _, _ := joined(); m.Org != "labs" || m.Server != tailnetOrigin {
		t.Errorf("joined %+v", m)
	}
}

func TestSetupNamingATailnetServerByAddressSavesItsOwnName(t *testing.T) {
	onTailnet(t).machine(t, adaLaptop)
	// The address a person typed, rather than the name the server's certificate is for.
	byAddress := "https://" + tailnetName + ":443/"
	if _, stderr, err := executeRoot(t, "init", "acme", "--server", byAddress, "--name", "laptop", "--no-daemon"); err != nil {
		t.Fatalf("init: %v\n%s", err, stderr)
	}
	if m, _, _ := joined(); m.Server != tailnetOrigin {
		t.Errorf("saved server %q, want %q", m.Server, tailnetOrigin)
	}
}

func TestSetupKeepsItsDefaultServerUnlessTheTailnetHasOne(t *testing.T) {
	elsewhere := httptest.NewServer(http.NotFoundHandler()) // a server that is in no tailnet, like every one before it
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
		{"--server names another", func(t *testing.T) { onTailnet(t).machine(t, adaLaptop) }, []string{"--server", elsewhere.URL}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newFakeMachine(t, "darwin") // and for the last case, another inside it
			tc.setup(t)
			start := time.Now()
			_, stderr, err := executeRoot(t, append([]string{"setup", "--name", "laptop", "--no-daemon", "--yes"}, tc.args...)...)
			// Not told how to join, it stops where it always has: nothing about Tailscale, nothing joined.
			if err == nil || !strings.Contains(err.Error(), "this machine is not in an org yet") || strings.Contains(stderr, "tailnet") {
				t.Fatalf("setup: %v\n%s", err, stderr)
			}
			if tc.args != nil && !strings.Contains(err.Error(), "--server "+elsewhere.URL) {
				t.Errorf("the command it prints dropped --server: %v", err)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
}
