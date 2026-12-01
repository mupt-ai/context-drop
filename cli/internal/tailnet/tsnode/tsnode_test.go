package tsnode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tailscale.com/ipn/store/mem"
	"tailscale.com/net/netns"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/tstest/integration"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/logger"

	"contextdrop.dev/context-drop/internal/orgserver"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/tailnet"
)

// These tests run the server as a real tsnet device in a tailnet of their own: Tailscale's test
// control server and relay, in this process, with other tsnet devices as the people's laptops. What
// the org server does with an identity is tested beside it, against a stand-in; what only a real
// tailnet can show is here: that the identity the server acts on is the one the tailnet gives.

// testTailnet is a tailnet with a Context Drop server in it.
type testTailnet struct {
	t          *testing.T
	control    *testcontrol.Server
	controlURL string
	// base is the server's address in the tailnet.
	base string
}

func newTestTailnet(t *testing.T) *testTailnet {
	t.Helper()
	netns.SetEnabled(false) // as tsnet's own tests do: no network namespaces under test
	t.Cleanup(func() { netns.SetEnabled(true) })
	control := &testcontrol.Server{
		DERPMap:        integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1"),
		DNSConfig:      &tailcfg.DNSConfig{Proxied: true},
		MagicDNSDomain: "tail-scale.ts.net",
		TagOwners:      map[string][]string{"tag:ci": {"tag:ci"}},
		Logf:           logger.Discard,
	}
	control.HTTPTestServer = httptest.NewUnstartedServer(control)
	control.HTTPTestServer.Start()
	t.Cleanup(control.HTTPTestServer.Close)
	tn := &testTailnet{t: t, control: control, controlURL: control.HTTPTestServer.URL}

	// The server joins the way it does in production: tsnet reads the control server's URL from the
	// environment.
	t.Setenv("TS_CONTROL_URL", tn.controlURL)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	node, err := Start(ctx, Options{Hostname: "context-drop", Dir: filepath.Join(t.TempDir(), "server")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Close() })

	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	orgs := orgserver.New(store, "", nil)
	orgs.Tailnet = true
	mux := http.NewServeMux()
	orgs.Register(mux)
	// The test tailnet issues no HTTPS certificates, so the server is reached on port 80. The tailnet
	// encrypts the connection either way, and who it comes from is asked the same way.
	ln, err := node.Listen(":80")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: node.Identify(mux)}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	ip, _ := node.srv.TailscaleIPs()
	tn.base = "http://" + ip.String()
	orgs.PublicURL = tn.base
	return tn
}

// device is another device in the tailnet. Each has a person of its own, unless it is tagged.
type device struct {
	t    *testing.T
	base string
	c    *http.Client
}

func (tn *testTailnet) device(name string, tags ...string) *device {
	tn.t.Helper()
	s := &tsnet.Server{Dir: filepath.Join(tn.t.TempDir(), name), ControlURL: tn.controlURL, Hostname: name,
		Store: new(mem.Store), Ephemeral: true, AdvertiseTags: tags, UserLogf: logger.Discard}
	tn.t.Cleanup(func() { s.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := s.Up(ctx); err != nil {
		tn.t.Fatal(err)
	}
	d := &device{t: tn.t, base: tn.base, c: s.HTTPClient()}
	d.c.Timeout = 5 * time.Second
	// The first connection between two devices waits on both reaching the relay.
	d.eventually("reach the server", func() bool {
		resp, err := d.c.Get(d.base + "/v1/tailnet/whoami")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	return d
}

func (d *device) eventually(what string, ok func() bool) {
	d.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			d.t.Fatalf("timed out waiting to %s", what)
		}
	}
}

func (d *device) whoami() pool.TailnetWho {
	d.t.Helper()
	who, ok, err := pool.TailnetWhoami(context.Background(), d.c, d.base)
	if err != nil || !ok {
		d.t.Fatalf("whoami: %v %v", ok, err)
	}
	return who
}

// post makes a machine API call from the device and returns the status and the body.
func (d *device) post(path, credential string, in any) (int, string) {
	d.t.Helper()
	body, _ := json.Marshal(in)
	req, _ := http.NewRequest("POST", d.base+path, bytes.NewReader(body))
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	resp, err := d.c.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestTheServerKnowsEachDeviceByWhatTheTailnetSaysOfIt(t *testing.T) {
	tn := newTestTailnet(t)
	laptop, other, ci := tn.device("ada-laptop"), tn.device("bob-laptop"), tn.device("ci-runner", "tag:ci")

	// A person's device is its person: the login the tailnet has for them, and the device's own name.
	ada, bob := laptop.whoami(), other.whoami()
	if !strings.HasSuffix(ada.Login, "@fake-control.example.net") || ada.Node != "ada-laptop" || !ada.CanCreate || len(ada.Tags) != 0 {
		t.Fatalf("who the server says Ada's laptop is: %+v", ada)
	}
	if bob.Login == ada.Login || bob.Node != "bob-laptop" {
		t.Fatalf("the server does not tell two people's devices apart: %+v and %+v", ada, bob)
	}
	// A tagged device is no person.
	if who := ci.whoami(); who.Login != "" || who.CanCreate || len(who.Tags) != 1 || who.Tags[0] != "tag:ci" || who.Node != "ci-runner" {
		t.Fatalf("who the server says the tagged device is: %+v", who)
	}

	// Ada starts an org from her laptop with nothing but being on the tailnet, and the machine's
	// credential is bound to that device: from Bob's, the same credential is refused.
	code, body := laptop.post("/v1/signup", "", map[string]string{"org": "lab", "machine": "laptop"})
	var m pool.JoinResponse
	if json.Unmarshal([]byte(body), &m); code != http.StatusCreated || m.Credential == "" {
		t.Fatalf("starting an org from Ada's laptop: %d %s", code, body)
	}
	if code, body := laptop.post("/v1/lab/list", m.Credential, pool.Selector{}); code != http.StatusOK {
		t.Fatalf("the credential from the device it was given to: %d %s", code, body)
	}
	if code, _ := other.post("/v1/lab/list", m.Credential, pool.Selector{}); code != http.StatusUnauthorized {
		t.Fatalf("the credential from another device: %d", code)
	}
	if orgs := laptop.whoami().Orgs; len(orgs) != 1 || orgs[0] != (pool.TailnetOrg{ID: "lab", Role: "owner"}) {
		t.Fatalf("Ada's orgs after starting lab: %+v", orgs)
	}

	// The tailnet's policy grants everyone a place in acme. The server reads the grant off the
	// connection, as it reads who the person is, so Bob is in acme without anything done here.
	grant, _ := json.Marshal(tailnet.Grant{Org: "acme", Role: "owner"})
	tn.control.SetGlobalAppCaps(tailcfg.PeerCapMap{tailnet.CapOrg: {tailcfg.RawMessage(grant)}})
	other.eventually("see the policy's grant", func() bool {
		orgs := other.whoami().Orgs
		return len(orgs) == 1 && orgs[0] == (pool.TailnetOrg{ID: "acme", Role: "owner"})
	})
	// A tagged device joins the org the grant names, as nobody's machine.
	ci.eventually("see the policy's grant on a tagged device", func() bool {
		orgs := ci.whoami().Orgs
		return len(orgs) == 1 && orgs[0].ID == "acme"
	})
	code, body = ci.post("/v1/tailnet/join", "", pool.TailnetJoin{Machine: "ci"})
	if json.Unmarshal([]byte(body), &m); code != http.StatusCreated || m.Org != "acme" {
		t.Fatalf("the tagged device joining the org it is granted: %d %s", code, body)
	}
	// Bob is in acme as well, but a credential is its own device's: the tailnet tells the two apart.
	if code, body := ci.post("/v1/acme/list", m.Credential, pool.Selector{}); code != http.StatusOK {
		t.Fatalf("the tagged device's credential from the tagged device: %d %s", code, body)
	}
	if code, _ := other.post("/v1/acme/list", m.Credential, pool.Selector{}); code != http.StatusUnauthorized {
		t.Fatalf("the tagged device's credential from the device of someone else in the org: %d", code)
	}
}
