package agentapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// A server running inside a Tailscale network (CONTEXT_DROP_TAILSCALE on the server) knows who each
// request comes from: the tailnet tells it the device and the person signed in to it. So a machine
// joins with no invite and no approval in a browser, and its credential works only from that device.
//
//	GET  /v1/tailnet/whoami   → TailnetWho; 404 on a server that is not in a tailnet
//	POST /v1/tailnet/join     ← TailnetJoin → JoinResponse (201)
//
// Join fails with these codes: "not_tailnet" (the request reached the server some other way than over
// the tailnet), "no_org" (the device can join no org: a person starts one with `init`, a tagged device
// needs a grant), "choose_org" (it can join several; name one), "forbidden" (it cannot join the org
// named), and "exists" (the org has a machine by that name).
//
// POST /v1/signup, which `init` calls, needs no admin token from a person on the tailnet: they start
// the org and own it, unless the server takes its orgs only from the tailnet's policy (CanCreate).

// TailnetWho is who the server sees a request coming from, and the orgs that device can join.
type TailnetWho struct {
	// Server is the server's origin in the tailnet, such as https://context-drop.tail1234.ts.net.
	Server string `json:"server"`
	// Login is the person signed in to the device, usually their work email, and Name how the
	// tailnet shows them. Both are empty for a tagged device, which belongs to no person.
	Login string `json:"login,omitempty"`
	Name  string `json:"name,omitempty"`
	// Node is the device's name in the tailnet, and Tags its tags when it is a tagged device.
	Node string   `json:"node"`
	Tags []string `json:"tags,omitempty"`
	// Orgs are the orgs a machine on this device can join.
	Orgs []TailnetOrg `json:"orgs"`
	// CanCreate reports whether this person may start a new org here.
	CanCreate bool `json:"can_create"`
}

// TailnetOrg is an org a device can join. Role is the person's role in it (owner or member), and
// empty for a tagged device.
type TailnetOrg struct {
	ID   string `json:"id"`
	Role string `json:"role,omitempty"`
}

// TailnetJoin asks to add the machine on this device to an org. Org may be empty when the device can
// join exactly one. OS and Version are what the machine runs, for the activity log.
type TailnetJoin struct {
	Machine string `json:"machine"`
	Org     string `json:"org,omitempty"`
	OS      string `json:"os,omitempty"`
	Version string `json:"version,omitempty"`
}

// TailnetWhoami asks server who it sees this device as. ok is false on a server that is not in a
// tailnet, which answers 404.
func TailnetWhoami(ctx context.Context, client *http.Client, server string) (who TailnetWho, ok bool, err error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(server, "/")+"/v1/tailnet/whoami", nil)
	if err != nil {
		return who, false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return who, false, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return who, false, nil
	case resp.StatusCode/100 != 2:
		return who, false, fmt.Errorf("%s from %s", resp.Status, server)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&who); err != nil {
		return who, false, err
	}
	return who, true, nil
}

// JoinTailnet adds the machine on this device to an org on a server in a tailnet, which knows the
// device and its person from the connection: no invite, and nobody to approve it.
func JoinTailnet(ctx context.Context, client *http.Client, server string, in TailnetJoin) (Membership, error) {
	server = strings.TrimRight(server, "/")
	var out JoinResponse
	if err := do(ctx, client, server+"/v1/tailnet/join", "", "", in, &out); err != nil {
		return Membership{}, err
	}
	return Membership{Server: server, Org: out.Org, Machine: out.Machine, Credential: out.Credential}, nil
}
