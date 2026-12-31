package boot

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/services/server/tailnet/tailnettest"
	"contextdrop.dev/context-drop/legacy/shared/config"
)

// With CONTEXT_DROP_TAILSCALE the server joins the tailnet and is reached there: over HTTPS under the
// name the tailnet gives it, with port 80 only sending people on to that. The listener on the host
// itself knows nobody, so nothing that asks who is calling answers there. The test tailnet issues no
// certificates, so the HTTPS port is only shown to be open; what is served on it is tested where the
// tailnet's answer is read (tsnode) and where it is acted on (orgserver).
func TestInATailnetTheServerIsReachedThereAndTheHostsOwnListenerKnowsNobody(t *testing.T) {
	name := "context-drop." + tailnettest.Domain
	tn := tailnettest.New(t, name)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	cfg := config.ServerConfig{Addr: addr, Storage: "local", DataDir: t.TempDir(), DefaultTTL: time.Hour, MaxTTL: 24 * time.Hour, MaxBytes: 1024,
		Tailscale: true, TailscaleHostname: "context-drop", TailscaleDir: filepath.Join(t.TempDir(), "tailscale")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runWithConfig(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the server stopped with: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Error("the server did not stop")
		}
	})

	laptop := tn.Device("ada-laptop")
	ip := laptop.AddressOf("context-drop")
	laptop.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var resp *http.Response
	laptop.Eventually("reach the server's port 80", func() bool {
		select {
		case err := <-done:
			t.Fatalf("the server did not start: %v", err)
		default:
		}
		r, err := laptop.HTTP.Post("http://"+ip+"/v1/tailnet/join?x=1", "application/json", nil)
		if err != nil {
			return false
		}
		r.Body.Close()
		resp = r
		return true
	})
	// 308, not 301 or 302: a CLI's POST is sent on as a POST.
	if resp.StatusCode != http.StatusPermanentRedirect || resp.Header.Get("Location") != "https://"+name+"/v1/tailnet/join?x=1" {
		t.Fatalf("port 80 on the tailnet: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if !laptop.Connects(ip + ":443") {
		t.Fatal("the server is not listening for HTTPS on the tailnet")
	}
	// The host's own listener is not in the tailnet: its port there is closed.
	_, port, _ := net.SplitHostPort(addr)
	if laptop.Connects(ip + ":" + port) {
		t.Fatalf("the host's own listener, port %s, is open on the tailnet", port)
	}

	// On the host itself the server is up, and takes nobody for a tailnet device.
	health, err := http.Get("http://" + addr + "/healthz")
	if err != nil || health.StatusCode != http.StatusOK {
		t.Fatalf("health check on the host: %v %v", health, err)
	}
	health.Body.Close()
	who, err := http.Get("http://" + addr + "/v1/tailnet/whoami")
	if err != nil {
		t.Fatal(err)
	}
	defer who.Body.Close()
	var e struct {
		Error agentapi.Error `json:"error"`
	}
	json.NewDecoder(who.Body).Decode(&e)
	if who.StatusCode != http.StatusForbidden || e.Error.Code != "not_tailnet" {
		t.Fatalf("asking the host's own listener who is calling: %d %+v", who.StatusCode, e.Error)
	}
}
