package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// A server inside a Tailscale network knows which device and person each request comes from, so a
// machine on that tailnet joins with neither an invite nor a browser: setup asks the server who it
// sees, picks the org, and joins.

// howTailnet is joining a server in a tailnet as the device this machine is.
const howTailnet = "tailnet"

// tailnetHost is the name a Context Drop server takes in its tailnet, unless its operator changes it.
const tailnetHost = "context-drop"

// tailnetLookup bounds looking for a server on this machine's tailnet; tailnetAsk asking one named.
const (
	tailnetLookup = 1500 * time.Millisecond
	tailnetAsk    = 5 * time.Second
)

// findOnTailnet looks for a Context Drop server among this machine's tailnet peers, and asks it who
// this device is. It says nothing, and finds nothing, when Tailscale is missing or not running.
func findOnTailnet(ctx context.Context) (agentapi.TailnetWho, bool) {
	ctx, cancel := context.WithTimeout(ctx, tailnetLookup)
	defer cancel()
	bin, err := lookPath("tailscale")
	if err != nil {
		return agentapi.TailnetWho{}, false
	}
	raw, err := exec.CommandContext(ctx, bin, "status", "--json").Output()
	if err != nil {
		return agentapi.TailnetWho{}, false
	}
	var st struct {
		BackendState string
		Peer         map[string]struct{ DNSName string }
	}
	if json.Unmarshal(raw, &st) != nil || st.BackendState != "Running" {
		return agentapi.TailnetWho{}, false
	}
	for _, peer := range st.Peer {
		name := strings.TrimSuffix(peer.DNSName, ".")
		if !strings.HasPrefix(name, tailnetHost+".") {
			continue
		}
		if who, ok, err := agentapi.TailnetWhoami(ctx, nil, "https://"+name); err == nil && ok {
			who.Server = cmp.Or(who.Server, "https://"+name)
			return who, true
		}
	}
	return agentapi.TailnetWho{}, false
}

// probeTailnet finds out whether the machine joins over a tailnet: a server found on it when none was
// named, or the server named, when it is in one. Either way, failing to find out is not an error.
func (p *setupPlan) probeTailnet(ctx context.Context, serverGiven bool) {
	if p.state.joined || p.flags.agentsOnly || p.how == howInvite {
		return
	}
	if !serverGiven {
		if who, ok := findOnTailnet(ctx); ok {
			p.server, p.tailnet, p.found = strings.TrimRight(who.Server, "/"), &who, true
		}
	} else {
		p.askTailnet(ctx)
	}
	if p.tailnet != nil && p.how == howBrowser {
		p.how = howTailnet
	}
}

// askTailnet asks the server whether it is in a tailnet, and who it sees this device as. A server in
// one is known by its own origin from then on: the name its certificate is for, never the address it
// was reached at.
func (p *setupPlan) askTailnet(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, tailnetAsk)
	defer cancel()
	p.tailnet = nil
	if who, ok, err := agentapi.TailnetWhoami(ctx, nil, p.server); err == nil && ok {
		p.tailnet = &who
		p.server = strings.TrimRight(cmp.Or(who.Server, p.server), "/")
	}
}

// tailnetWho is how the tailnet knows this device: its person's login, or for a tagged device its name.
func (p *setupPlan) tailnetWho() string {
	return cmp.Or(p.tailnet.Login, p.tailnet.Node)
}

// foundLine says where setup found a server, for a run that named none.
func (p *setupPlan) foundLine() string {
	return fmt.Sprintf("Found Context Drop on your tailnet: %s, signed in as %s", p.server, p.tailnetWho())
}

func (p *setupPlan) tailnetOrgs() []string {
	var ids []string
	for _, o := range p.tailnet.Orgs {
		ids = append(ids, o.ID)
	}
	return ids
}

// pickTailnetOrg settles which org to join when nobody can be asked: the one named, or the only one,
// or an error that says what to run instead.
func (p *setupPlan) pickTailnetOrg() error {
	ids := p.tailnetOrgs()
	host := hostOf(p.server)
	switch {
	case p.joinOrg != "" && !slices.Contains(ids, p.joinOrg):
		can := "no org"
		if len(ids) > 0 {
			can = strings.Join(ids, ", ")
		}
		return fmt.Errorf("%s cannot join %s on %s; it can join %s", p.tailnetWho(), p.joinOrg, host, can)
	case p.joinOrg != "":
		return nil
	case len(ids) == 1:
		p.joinOrg = ids[0]
		return nil
	case len(ids) > 1:
		q := *p
		q.flags.org = ids[0]
		return fmt.Errorf("%s can join %s on %s; name one with --org:\n\n  %s", p.tailnetWho(), strings.Join(ids, ", "), host, q.command(false))
	case p.tailnet.CanCreate:
		return fmt.Errorf("%s has no org for %s yet. Start one:\n\n  cdrop init ORG --server %s", host, p.tailnetWho(), p.server)
	}
	return fmt.Errorf("no org on %s lets %s join; ask whoever runs it for a grant", host, p.tailnetWho())
}

// joinTailnet adds this machine to the chosen org as the device the tailnet says it is.
func (p *setupPlan) joinTailnet(ctx context.Context) (agentapi.Membership, error) {
	return agentapi.JoinTailnet(ctx, nil, p.server, agentapi.TailnetJoin{Machine: p.name, Org: p.joinOrg, OS: osName(), Version: version})
}
