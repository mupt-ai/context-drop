// Package tailnettest is a Tailscale network for tests: Tailscale's own test control server and
// relay, in the test's process, which real tsnet devices join. Nothing in it reaches the internet.
// It issues no HTTPS certificates, so a TLS handshake with a device in it fails.
package tailnettest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"tailscale.com/ipn/store/mem"
	"tailscale.com/net/netns"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/tstest/integration"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/logger"

	"contextdrop.dev/context-drop/legacy/services/server/tailnet"
)

// Domain is the tailnet's MagicDNS domain: a device named NAME is NAME.Domain.
const Domain = "tail-scale.ts.net"

// Tailnet is a tailnet of the test's own. The tag "tag:ci" exists in it.
type Tailnet struct {
	t       testing.TB
	control *testcontrol.Server
	// ControlURL is the control server devices join through; a server under test takes it from
	// TS_CONTROL_URL, which New sets.
	ControlURL string
}

// New starts a tailnet and points TS_CONTROL_URL at it, so a server started by the test joins it as
// it would join a real one. httpsNames are the names the tailnet says it gives HTTPS to, as a real
// tailnet with HTTPS turned on does for each device; with none, HTTPS is off.
func New(t testing.TB, httpsNames ...string) *Tailnet {
	t.Helper()
	netns.SetEnabled(false) // as tsnet's own tests do: no network namespaces under test
	t.Cleanup(func() { netns.SetEnabled(true) })
	control := &testcontrol.Server{
		DERPMap:        integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1"),
		DNSConfig:      &tailcfg.DNSConfig{Proxied: true, CertDomains: httpsNames},
		MagicDNSDomain: Domain,
		TagOwners:      map[string][]string{"tag:ci": {"tag:ci"}},
		Logf:           logger.Discard,
	}
	control.HTTPTestServer = httptest.NewUnstartedServer(control)
	control.HTTPTestServer.Start()
	t.Cleanup(control.HTTPTestServer.Close)
	t.Setenv("TS_CONTROL_URL", control.HTTPTestServer.URL)
	return &Tailnet{t: t, control: control, ControlURL: control.HTTPTestServer.URL}
}

// Grant has the tailnet's policy grant every device a place in an org, as a policy file's grant from
// everyone to everyone would.
func (tn *Tailnet) Grant(g tailnet.Grant) {
	raw, _ := json.Marshal(g)
	tn.control.SetGlobalAppCaps(tailcfg.PeerCapMap{tailnet.CapOrg: {tailcfg.RawMessage(raw)}})
}

// Device is another device in the tailnet: someone's laptop, or with tags a tagged device. Each
// untagged device has a person of its own.
type Device struct {
	t   testing.TB
	srv *tsnet.Server
	// HTTP makes requests from the device, over the tailnet.
	HTTP *http.Client
}

// Device adds a device to the tailnet.
func (tn *Tailnet) Device(name string, tags ...string) *Device {
	tn.t.Helper()
	s := &tsnet.Server{Dir: filepath.Join(tn.t.TempDir(), name), ControlURL: tn.ControlURL, Hostname: name,
		Store: new(mem.Store), Ephemeral: true, AdvertiseTags: tags, UserLogf: logger.Discard}
	tn.t.Cleanup(func() { s.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := s.Up(ctx); err != nil {
		tn.t.Fatal(err)
	}
	d := &Device{t: tn.t, srv: s, HTTP: s.HTTPClient()}
	d.HTTP.Timeout = 5 * time.Second
	return d
}

// AddressOf is the tailnet address of the device with this name, once this device knows of it.
func (d *Device) AddressOf(name string) string {
	d.t.Helper()
	lc, err := d.srv.LocalClient()
	if err != nil {
		d.t.Fatal(err)
	}
	var addr string
	d.Eventually("learn of "+name, func() bool {
		st, err := lc.Status(context.Background())
		if err != nil {
			return false
		}
		for _, p := range st.Peer {
			if p.HostName == name && len(p.TailscaleIPs) > 0 {
				addr = p.TailscaleIPs[0].String()
				return true
			}
		}
		return false
	})
	return addr
}

// Connects reports whether the device can open a TCP connection to an address in the tailnet.
func (d *Device) Connects(addr string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := d.srv.Dial(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Eventually waits for something that takes the tailnet a moment: two devices finding each other,
// or a change to the policy reaching them.
func (d *Device) Eventually(what string, ok func() bool) {
	d.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			d.t.Fatalf("timed out waiting to %s", what)
		}
	}
}
