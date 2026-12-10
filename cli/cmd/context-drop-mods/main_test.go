package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/pool"
)

type sigtermGateExt struct {
	arrived chan string
	release chan struct{}
}

func (g *sigtermGateExt) Name() string           { return "gate" }
func (g *sigtermGateExt) Capabilities() []string { return []string{"gate"} }
func (g *sigtermGateExt) Owns(string) bool       { return false }
func (g *sigtermGateExt) Register(*http.ServeMux, extensions.Host) error {
	return nil
}
func (g *sigtermGateExt) Send(context.Context, extensions.Caller, string, string, string, string) (pool.SendResult, *pool.Error) {
	return pool.SendResult{}, pool.Errorf("unsupported", "no send")
}
func (g *sigtermGateExt) HandleMethod(w http.ResponseWriter, r *http.Request, c extensions.Caller, method string) bool {
	if method != "wait" {
		return false
	}
	if !extensions.Allowed(w, c, "gate") {
		return true
	}
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	select {
	case g.arrived <- tok:
	default:
	}
	select {
	case <-g.release:
	case <-r.Context().Done():
	}
	extensions.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return true
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestSIGTERMRevokesInFlightModToken(t *testing.T) {
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}

	// Build the standalone context-drop-mods binary into a temp directory.
	bin := filepath.Join(t.TempDir(), "context-drop-mods")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build context-drop-mods: %v\n%s", err, out)
	}

	// Start an org server with a gate extension.
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.CreateOrg("acme"); err != nil {
		t.Fatal(err)
	}
	const secret = "sigterm-test-secret"
	gate := &sigtermGateExt{arrived: make(chan string, 1), release: make(chan struct{})}
	srv := orgserver.New(store, "admin", nil)
	srv.ModsSecret = secret
	srv.Extensions = []extensions.Extension{gate}

	port := freePort(t)
	modsURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	modsDB := filepath.Join(t.TempDir(), "mods.db")

	mux := http.NewServeMux()
	srv.Register(mux)
	orgHTTP := httptest.NewServer(mux)
	t.Cleanup(orgHTTP.Close)
	srv.Mods = &mods.HTTPClient{BaseURL: modsURL, Secret: secret, APIBase: orgHTTP.URL, Timeout: 20 * time.Second}

	// Start context-drop-mods as a real child process.
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		fmt.Sprintf("CONTEXT_DROP_MODS_ADDR=127.0.0.1:%d", port),
		"CONTEXT_DROP_MODS_SECRET="+secret,
		"CONTEXT_DROP_MODS_DB="+modsDB,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start context-drop-mods: %v", err)
	}
	procDone := make(chan error, 1)
	go func() { procDone <- cmd.Wait() }()
	t.Cleanup(func() {
		select {
		case <-gate.release:
		default:
			close(gate.release)
		}
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})

	// Wait for /healthz.
	deadline := time.Now().Add(10 * time.Second)
	for {
		res, err := http.Get(modsURL + "/healthz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("context-drop-mods did not become healthy")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Deploy a mod that calls gate.wait and stays live until cancelled.
	src := `import { mod } from "@contextdrop/mod"
export default mod({
  name: "sleeper",
  description: "Stays open for SIGTERM test",
  can: ["list", "gate"],
  async run(_, cd) {
    return await cd.ext("gate").call("wait", {})
  },
})`
	meta, err := srv.Mods.Describe(t.Context(), src, []string{"list", "read", "send", "call", "kv", "gate"})
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if _, err := srv.Mods.Put(t.Context(), "acme", "laptop", src, meta); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Start the mod call in the background.
	callDone := make(chan error, 1)
	go func() {
		_, err := srv.Mods.Call(context.Background(), "acme", "sleeper", json.RawMessage(`{}`), mods.Caller{Kind: "machine", Machine: "laptop"}, 0)
		callDone <- err
	}()

	var capturedTok string
	select {
	case capturedTok = <-gate.arrived:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for mod to hit gate")
	}

	postList := func(tok string) int {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, orgHTTP.URL+"/v1/acme/list", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	// Sanity check: token works while the call is running.
	if status := postList(capturedTok); status != http.StatusOK {
		t.Fatalf("POST /list while running = %d, want 200", status)
	}

	// Send SIGTERM mid-call to context-drop-mods.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	select {
	case err := <-procDone:
		if err != nil {
			t.Fatalf("context-drop-mods exited with error after SIGTERM: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("context-drop-mods did not exit promptly on SIGTERM")
	}

	// Wait for the in-flight Call RPC to unwind too.
	select {
	case <-callDone:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight Call did not unwind after SIGTERM")
	}

	// Verify the token was explicitly revoked on the org server before exit (401, not 503!).
	g, ok := mods.VerifyGrant(secret, capturedTok, time.Now())
	if !ok {
		t.Fatal("captured token failed local VerifyGrant")
	}
	revoked, err := store.IsModCallRevoked(g.CallID)
	if err != nil || !revoked {
		t.Fatalf("IsModCallRevoked(%q) = %v, %v; want true, nil", g.CallID, revoked, err)
	}
	if status := postList(capturedTok); status != http.StatusUnauthorized {
		t.Fatalf("POST /list after SIGTERM mid-call = %d, want 401", status)
	}
}
