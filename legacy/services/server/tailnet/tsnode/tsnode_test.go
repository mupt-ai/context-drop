package tsnode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver"
	"contextdrop.dev/context-drop/legacy/services/server/tailnet"
	"contextdrop.dev/context-drop/legacy/services/server/tailnet/tailnettest"
)

// These tests run the server as a real tsnet device in a tailnet of their own: Tailscale's test
// control server and relay, in this process, with other tsnet devices as the people's laptops. What
// the org server does with an identity is tested beside it, against a stand-in; what only a real
// tailnet can show is here: that the identity the server acts on is the one the tailnet gives.

// server is a Context Drop server in a tailnet, reached at base.
func newServer(t *testing.T) (tn *tailnettest.Tailnet, base string) {
	t.Helper()
	tn = tailnettest.New(t)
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
	base = "http://" + ip.String()
	orgs.PublicURL = base
	return tn, base
}

// device is another device in the tailnet, talking to the server.
type device struct {
	*tailnettest.Device
	t    *testing.T
	base string
}

func newDevice(t *testing.T, tn *tailnettest.Tailnet, base, name string, tags ...string) *device {
	t.Helper()
	d := &device{Device: tn.Device(name, tags...), t: t, base: base}
	// The first connection between two devices waits on both reaching the relay.
	d.Eventually("reach the server", func() bool {
		resp, err := d.HTTP.Get(base + "/v1/tailnet/whoami")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	return d
}

func (d *device) whoami() agentapi.TailnetWho {
	d.t.Helper()
	who, ok, err := agentapi.TailnetWhoami(context.Background(), d.HTTP, d.base)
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
	req.Header.Set("Content-Type", "application/json")
	if credential != "" {
		req.Header.Set("Authorization", "Bearer "+credential)
	}
	resp, err := d.HTTP.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestTheServerKnowsEachDeviceByWhatTheTailnetSaysOfIt(t *testing.T) {
	tn, base := newServer(t)
	laptop, other, ci := newDevice(t, tn, base, "ada-laptop"), newDevice(t, tn, base, "bob-laptop"), newDevice(t, tn, base, "ci-runner", "tag:ci")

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
	var m agentapi.JoinResponse
	if json.Unmarshal([]byte(body), &m); code != http.StatusCreated || m.Credential == "" {
		t.Fatalf("starting an org from Ada's laptop: %d %s", code, body)
	}
	if code, body := laptop.post("/v1/lab/list", m.Credential, agentapi.Selector{}); code != http.StatusOK {
		t.Fatalf("the credential from the device it was given to: %d %s", code, body)
	}
	if code, _ := other.post("/v1/lab/list", m.Credential, agentapi.Selector{}); code != http.StatusUnauthorized {
		t.Fatalf("the credential from another device: %d", code)
	}
	if orgs := laptop.whoami().Orgs; len(orgs) != 1 || orgs[0] != (agentapi.TailnetOrg{ID: "lab", Role: "owner"}) {
		t.Fatalf("Ada's orgs after starting lab: %+v", orgs)
	}

	// The tailnet's policy grants everyone a place in acme. The server reads the grant off the
	// connection, as it reads who the person is, so Bob is in acme without anything done here.
	tn.Grant(tailnet.Grant{Org: "acme", Role: "owner"})
	other.Eventually("see the policy's grant", func() bool {
		orgs := other.whoami().Orgs
		return len(orgs) == 1 && orgs[0] == (agentapi.TailnetOrg{ID: "acme", Role: "owner"})
	})
	// A tagged device joins the org the grant names, as nobody's machine.
	ci.Eventually("see the policy's grant on a tagged device", func() bool {
		orgs := ci.whoami().Orgs
		return len(orgs) == 1 && orgs[0].ID == "acme"
	})
	code, body = ci.post("/v1/tailnet/join", "", agentapi.TailnetJoin{Machine: "ci"})
	if json.Unmarshal([]byte(body), &m); code != http.StatusCreated || m.Org != "acme" {
		t.Fatalf("the tagged device joining the org it is granted: %d %s", code, body)
	}
	// Bob is in acme as well, but a credential is its own device's: the tailnet tells the two apart.
	if code, body := ci.post("/v1/acme/list", m.Credential, agentapi.Selector{}); code != http.StatusOK {
		t.Fatalf("the tagged device's credential from the tagged device: %d %s", code, body)
	}
	if code, _ := other.post("/v1/acme/list", m.Credential, agentapi.Selector{}); code != http.StatusUnauthorized {
		t.Fatalf("the tagged device's credential from the device of someone else in the org: %d", code)
	}
}
