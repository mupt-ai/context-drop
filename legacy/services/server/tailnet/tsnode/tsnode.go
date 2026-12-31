// Package tsnode makes the server a device in a Tailscale network, with tsnet: it joins the tailnet
// itself, with no Tailscale installed beside it, serves HTTPS under the tailnet's own name for it,
// and asks the tailnet who each connection comes from.
package tsnode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"

	"contextdrop.dev/context-drop/legacy/services/server/tailnet"
)

// Options say how the server joins its tailnet. The auth key and, for a control server other than
// Tailscale's own such as Headscale, its URL come from TS_AUTHKEY and TS_CONTROL_URL, which tsnet
// reads itself.
type Options struct {
	// Hostname is the server's name in the tailnet; people open https://HOSTNAME.<tailnet>.ts.net.
	Hostname string
	// Dir keeps the device's keys, so a restart is the same device. It must survive restarts and be
	// readable by nobody else: whoever holds it is the server, to the tailnet.
	Dir string
	Log *slog.Logger
}

// Node is the server's place in the tailnet.
type Node struct {
	srv *tsnet.Server
	lc  *local.Client
	log *slog.Logger
	// name is the server's full name in the tailnet, when the tailnet gives its devices HTTPS names.
	name string
}

// joinWait is how long Start waits for the device to be let into the tailnet. With no auth key, that
// takes a person opening the link it logs.
const joinWait = 10 * time.Minute

// Start joins the tailnet and waits until the server is on it.
func Start(ctx context.Context, o Options) (*Node, error) {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("the tailnet state directory: %w", err)
	}
	srv := &tsnet.Server{
		Hostname: o.Hostname,
		Dir:      o.Dir,
		// What tsnet has to tell the operator: above all the link to open when there is no auth key.
		UserLogf: func(format string, args ...any) { o.Log.Info("tailscale: " + fmt.Sprintf(format, args...)) },
	}
	ctx, cancel := context.WithTimeout(ctx, joinWait)
	defer cancel()
	st, err := srv.Up(ctx)
	if err != nil {
		srv.Close()
		return nil, fmt.Errorf("join the tailnet (set TS_AUTHKEY, or open the link logged above): %w", err)
	}
	lc, err := srv.LocalClient()
	if err != nil {
		srv.Close()
		return nil, err
	}
	n := &Node{srv: srv, lc: lc, log: o.Log}
	if len(st.CertDomains) > 0 {
		n.name = st.CertDomains[0]
	}
	return n, nil
}

// Close takes the server off the tailnet.
func (n *Node) Close() error { return n.srv.Close() }

// URL is where the tailnet's devices reach the server over HTTPS, or empty when the tailnet does not
// give its devices HTTPS names (MagicDNS and HTTPS certificates, both in its DNS settings).
func (n *Node) URL() string {
	if n.name == "" {
		return ""
	}
	return "https://" + n.name
}

// ListenTLS listens on the tailnet for HTTPS, with a certificate for the server's tailnet name that
// tsnet gets and renews.
func (n *Node) ListenTLS() (net.Listener, error) { return n.srv.ListenTLS("tcp", ":443") }

// Listen listens on the tailnet without TLS. The tailnet still encrypts the connection between the
// two devices.
func (n *Node) Listen(addr string) (net.Listener, error) { return n.srv.Listen("tcp", addr) }

// ListenFunnel listens for HTTPS from the public internet, through Tailscale Funnel, and from nowhere
// else: connections from the tailnet's own devices go to ListenTLS. The tailnet's policy must let
// this device use Funnel.
func (n *Node) ListenFunnel() (net.Listener, error) {
	return n.srv.ListenFunnel("tcp", ":443", tsnet.FunnelOnly())
}

// Identify wraps a handler for a listener on the tailnet: each request reaches h knowing which
// device it came from (see the tailnet package). A request the tailnet cannot name is refused, so h
// takes nobody on trust.
func (n *Node) Identify(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr := r.RemoteAddr
		again := func(ctx context.Context) (tailnet.Identity, error) { return n.whoIs(ctx, addr) }
		id, err := n.whoIs(r.Context(), addr)
		if errors.Is(err, tailnet.ErrGone) {
			http.Error(w, "the tailnet does not say who this connection is from", http.StatusForbidden)
			return
		}
		if err != nil {
			// Not a refusal: a daemon takes 401 and 403 as its machine being removed, and stops.
			n.log.Warn("ask the tailnet who a connection is from", "addr", addr, "err", err)
			http.Error(w, "the tailnet did not answer who this connection is from; try again", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r.WithContext(tailnet.With(r.Context(), id, again)))
	})
}

// whoIs asks the tailnet which device an address is: tailnet.ErrGone when it has none.
func (n *Node) whoIs(ctx context.Context, addr string) (tailnet.Identity, error) {
	who, err := n.lc.WhoIs(ctx, addr)
	if errors.Is(err, local.ErrPeerNotFound) || (err == nil && (who.Node == nil || who.UserProfile == nil)) {
		return tailnet.Identity{}, tailnet.ErrGone
	}
	if err != nil {
		return tailnet.Identity{}, err
	}
	return identity(who, n.log), nil
}

// identity is a tailnet's answer about a device, as the server reads it.
func identity(who *apitype.WhoIsResponse, log *slog.Logger) tailnet.Identity {
	id := tailnet.Identity{NodeID: string(who.Node.StableID), Node: who.Node.ComputedName, Tags: who.Node.Tags}
	if id.Node == "" {
		id.Node, _, _ = strings.Cut(who.Node.Name, ".")
	}
	// A tagged device's "user" is a placeholder the tailnet gives every tagged device: no person.
	if !who.Node.IsTagged() {
		id.UserID = strconv.FormatInt(int64(who.UserProfile.ID), 10)
		id.Login = who.UserProfile.LoginName
		id.Name = who.UserProfile.DisplayName
	}
	grants, err := tailcfg.UnmarshalCapJSON[tailnet.Grant](who.CapMap, tailnet.CapOrg)
	if err != nil {
		// A grant that cannot be read grants nothing.
		log.Warn("ignoring this device's grants: the tailnet policy's "+tailnet.CapOrg+" values must be {\"org\": …, \"role\": …}", "device", id.Node, "err", err)
		grants = nil
	}
	id.Grants = grants
	return id
}
