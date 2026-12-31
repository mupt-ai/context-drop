package local

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Daemon keeps this machine connected to its org: it reports the machine's
// agents and answers the calls the server relays to it.
type Daemon struct {
	agentapi.Membership
	Local agentapi.Local
	// Accept is whose messages Local accepts (see AcceptOrg), told to the server for the console.
	Accept string
	// AllowStart is who may start agents on this machine (Shared.AllowStart), told to the server so it
	// can tell each machine whether a start from it would be let through.
	AllowStart []string
	Log        *slog.Logger
	// ScanEvery is how often agents are rediscovered (default 2s); a changed
	// list is sent at once, an unchanged one every Heartbeat (default 30s).
	ScanEvery time.Duration
	Heartbeat time.Duration
	// PingEvery is how often the server is asked whether it is still there, and how long it has to
	// answer (default 15s).
	PingEvery time.Duration
	// Answering, when set, counts the calls being answered, so whoever runs the daemon can restart it
	// between them.
	Answering *atomic.Int64
}

// refusedRetry caps the wait between tries while the server refuses the credential.
const refusedRetry = 5 * time.Minute

// dialTimeout is how long connecting to the server may take.
const dialTimeout = 30 * time.Second

// Run connects and reconnects until ctx ends or the server says it took the machine out of the org.
// A credential the server only refuses is tried again, less often: a server that cannot reach its
// store for a while refuses credentials it would take.
func (d Daemon) Run(ctx context.Context) error {
	backoff := time.Second
	refused := false
	for {
		connected, err := d.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		var removed *agentapi.RemovedError
		if errors.As(err, &removed) && removed.Reason != "" {
			return err
		}
		if connected {
			backoff, refused = time.Second, false
		}
		limit := 30 * time.Second
		if removed != nil {
			limit = refusedRetry
			if !refused {
				d.log().Error(err.Error())
				d.log().Warn("trying again, in case the server only failed to check the credential", "max_wait", refusedRetry)
				refused = true
			}
		}
		d.log().Warn("disconnected from org; retrying", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, limit)
	}
}

func (d Daemon) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

// session runs one connection. connected reports whether it got as far as
// connecting, so a long session resets the reconnect backoff.
func (d Daemon) session(ctx context.Context) (connected bool, err error) {
	url := "ws" + strings.TrimPrefix(d.Server, "http") + "/v1/" + d.Org + "/connect"
	header := http.Header{"Authorization": {"Bearer " + d.Credential}}
	if d.Accept != "" {
		header.Set(agentapi.AcceptHeader, d.Accept)
	}
	header.Set(agentapi.AllowStartHeader, cmp.Or(strings.Join(d.AllowStart, ","), agentapi.StartNobody))
	dialing, dialed := context.WithTimeout(ctx, dialTimeout)
	conn, resp, err := websocket.Dial(dialing, url, &websocket.DialOptions{HTTPHeader: header})
	dialed()
	if err != nil {
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return false, &agentapi.RemovedError{Org: d.Org}
		}
		return false, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	d.log().Info("connected to org", "org", d.Org, "machine", d.Machine)

	ctx, cancel := context.WithCancelCause(ctx)
	// The report is over before this returns: it reads the machine, which whoever ran the daemon may
	// change or tear down once it has stopped.
	var reporting sync.WaitGroup
	defer reporting.Wait()
	defer cancel(nil)
	go d.keepAlive(ctx, conn, cancel)
	reporting.Add(1)
	go func() {
		defer reporting.Done()
		d.report(ctx, conn)
	}()
	for {
		var f agentapi.Frame
		if err := wsjson.Read(ctx, conn, &f); err != nil {
			var closed websocket.CloseError
			if errors.As(err, &closed) && closed.Code == agentapi.CloseRemoved {
				return true, &agentapi.RemovedError{Org: d.Org, Reason: closed.Reason}
			}
			if gone := context.Cause(ctx); gone != nil {
				return true, gone
			}
			return true, err
		}
		if f.Type == "call" {
			if d.Answering != nil {
				d.Answering.Add(1)
			}
			go func() {
				if d.Answering != nil {
					defer d.Answering.Add(-1)
				}
				d.answer(ctx, conn, f)
			}()
		}
	}
}

// keepAlive ends the session once the server leaves a ping unanswered. A connection whose network went
// away, such as one from an address this machine no longer has, gives no error until the system stops
// resending on it, minutes later; until then the org sees the machine offline.
func (d Daemon) keepAlive(ctx context.Context, conn *websocket.Conn, end context.CancelCauseFunc) {
	every := d.PingEvery
	if every <= 0 {
		every = 15 * time.Second
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		// A write stuck on the connection holds the ping back too, so this also ends those.
		pinging, cancel := context.WithTimeout(ctx, every)
		err := conn.Ping(pinging)
		late := pinging.Err() != nil
		cancel()
		if late {
			end(fmt.Errorf("the server did not answer a ping within %s", every))
			return
		}
		if err != nil {
			conn.CloseNow() // the read under way says why
			return
		}
	}
}

// report sends the agent list whenever it changes, and at least every heartbeat.
func (d Daemon) report(ctx context.Context, conn *websocket.Conn) {
	scan, beat := d.ScanEvery, d.Heartbeat
	if scan <= 0 {
		scan = 2 * time.Second
	}
	if beat <= 0 {
		beat = 30 * time.Second
	}
	var last []byte
	var sent time.Time
	for {
		list, err := d.Local.Agents(ctx)
		if err != nil {
			d.log().Warn("listing local agents failed", "err", err)
		} else {
			if list == nil {
				list = []agentapi.Agent{}
			}
			cur, _ := json.Marshal(list)
			if !bytes.Equal(cur, last) || time.Since(sent) >= beat {
				if err := wsjson.Write(ctx, conn, agentapi.Frame{Type: "agents", Agents: list}); err != nil {
					return
				}
				last, sent = cur, time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(scan):
		}
	}
}

func (d Daemon) answer(ctx context.Context, conn *websocket.Conn, call agentapi.Frame) {
	reply := agentapi.Frame{Type: "result", ID: call.ID}
	out, err := d.dispatch(ctx, call)
	if err != nil {
		reply.Error = agentapi.AsError(err)
	} else {
		reply.Output, _ = json.Marshal(out)
	}
	if err := wsjson.Write(ctx, conn, reply); err != nil {
		d.log().Warn("replying to the org failed", "call", call.Name, "err", err)
	}
}

func (d Daemon) dispatch(ctx context.Context, call agentapi.Frame) (any, error) {
	switch call.Name {
	case agentapi.CallHireStop, agentapi.CallHireStart, agentapi.CallHireStartsIn, agentapi.CallHireSessions:
		var arg struct {
			HireScope *agentapi.AuthorizedHireStart `json:"hire_scope"`
		}
		if err := json.Unmarshal(call.Input, &arg); err != nil {
			return nil, err
		}
		fingerprint := sha256.Sum256([]byte(d.Credential))
		if d.Credential == "" || arg.HireScope == nil || arg.HireScope.TargetCredentialHash != hex.EncodeToString(fingerprint[:]) {
			return nil, agentapi.Errorf("forbidden", "this hire scope was not approved for this machine registration")
		}
	}
	return agentapi.Dispatch(ctx, d.Local, call.Name, call.Input)
}
