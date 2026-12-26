package pool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Daemon keeps this machine connected to its org: it reports the machine's
// agents and answers the calls the server relays to it.
type Daemon struct {
	Membership
	Local Local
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
	// Answering, when set, counts the calls being answered, so whoever runs the daemon can restart it
	// between them.
	Answering *atomic.Int64
}

// ErrRevoked means the server no longer accepts this machine's credential: it left or was removed.
// The error Run returns for it is a *RemovedError.
var ErrRevoked = errors.New("the org no longer accepts this machine")

// refusedRetry caps the wait between tries while the server refuses the credential.
const refusedRetry = 5 * time.Minute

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
		var removed *RemovedError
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
		header.Set(AcceptHeader, d.Accept)
	}
	header.Set(AllowStartHeader, firstNonEmpty(strings.Join(d.AllowStart, ","), StartNobody))
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return false, &RemovedError{Org: d.Org}
		}
		return false, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	d.log().Info("connected to org", "org", d.Org, "machine", d.Machine)

	ctx, cancel := context.WithCancel(ctx)
	// The report is over before this returns: it reads the machine, which whoever ran the daemon may
	// change or tear down once it has stopped.
	var reporting sync.WaitGroup
	defer reporting.Wait()
	defer cancel()
	reporting.Add(1)
	go func() {
		defer reporting.Done()
		d.report(ctx, conn)
	}()
	for {
		var f Frame
		if err := wsjson.Read(ctx, conn, &f); err != nil {
			var closed websocket.CloseError
			if errors.As(err, &closed) && closed.Code == CloseRemoved {
				return true, &RemovedError{Org: d.Org, Reason: closed.Reason}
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
				list = []Agent{}
			}
			cur, _ := json.Marshal(list)
			if !bytes.Equal(cur, last) || time.Since(sent) >= beat {
				if err := wsjson.Write(ctx, conn, Frame{Type: "agents", Agents: list}); err != nil {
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

func (d Daemon) answer(ctx context.Context, conn *websocket.Conn, call Frame) {
	reply := Frame{Type: "result", ID: call.ID}
	out, err := d.dispatch(ctx, call)
	if err != nil {
		reply.Error = AsError(err)
	} else {
		reply.Output, _ = json.Marshal(out)
	}
	if err := wsjson.Write(ctx, conn, reply); err != nil {
		d.log().Warn("replying to the org failed", "call", call.Name, "err", err)
	}
}

func (d Daemon) dispatch(ctx context.Context, call Frame) (any, error) {
	switch call.Name {
	case CallHireStart, CallHireStartsIn, CallHireSessions:
		var arg struct {
			HireScope *AuthorizedHireStart `json:"hire_scope"`
		}
		if err := json.Unmarshal(call.Input, &arg); err != nil {
			return nil, err
		}
		fingerprint := sha256.Sum256([]byte(d.Credential))
		if d.Credential == "" || arg.HireScope == nil || arg.HireScope.TargetCredentialHash != hex.EncodeToString(fingerprint[:]) {
			return nil, Errorf("forbidden", "this hire scope was not approved for this machine registration")
		}
	}
	return Dispatch(ctx, d.Local, call.Name, call.Input)
}

// Dispatch answers one call the server relays to a machine: a read, a send, or an ask.
func Dispatch(ctx context.Context, local Local, name string, input json.RawMessage) (any, error) {
	switch name {
	case "read":
		var in LocalRead
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return local.Read(ctx, in)
	case "send":
		var in LocalSend
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return local.Send(ctx, in)
	case "ask":
		var in LocalAsk
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return local.Ask(ctx, in)
	case "seen":
		var in LocalSeen
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return local.Seen(ctx, in)
	case CallHireStart:
		var in LocalStart
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if m, ok := local.(interface {
			startHire(context.Context, LocalStart) (StartResult, error)
		}); ok {
			return m.startHire(ctx, in)
		}
	case CallHireStartsIn:
		var in LocalStartsIn
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if m, ok := local.(interface {
			hireStartsIn(context.Context, LocalStartsIn) (StartPlace, error)
		}); ok {
			return m.hireStartsIn(ctx, in)
		}
	case CallHireSessions:
		var in LocalSessions
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if m, ok := local.(interface {
			hireSessions(context.Context, LocalSessions) (SessionsResult, error)
		}); ok {
			return m.hireSessions(ctx, in)
		}
	case CallStart, CallStartWith, CallStartLaunch, CallStartWorktree, CallStartWorktreeScoped:
		var in LocalStart
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if name == CallStartWorktreeScoped {
			checked, ok := local.(interface {
				startScoped(context.Context, LocalStart) (StartResult, error)
			})
			if !ok {
				return nil, Errorf("unsupported", "this daemon cannot verify a worktree repository")
			}
			return checked.startScoped(ctx, in)
		}
		starter, ok := local.(Starter)
		if !ok {
			return nil, Errorf("unsupported", "this machine's Context Drop cannot start agents")
		}
		return starter.Start(ctx, in)
	case CallStartsIn:
		var in LocalStartsIn
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		placer, ok := local.(StartPlacer)
		if !ok {
			return nil, Errorf("unsupported", "this machine's Context Drop cannot say where agents start")
		}
		return placer.StartsIn(ctx, in)
	case CallEvents:
		var in LocalEvents
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		reader, ok := local.(EventReader)
		if !ok {
			return nil, Errorf("unsupported", "this machine cannot read agents' events")
		}
		return reader.Events(ctx, in)
	case CallApprovals:
		var in LocalApprovals
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		a, ok := local.(Approver)
		if !ok {
			return nil, Errorf("unsupported", "this machine cannot answer agents' prompts")
		}
		return a.Approvals(ctx, in)
	case CallDecide:
		var in LocalDecide
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		a, ok := local.(Approver)
		if !ok {
			return nil, Errorf("unsupported", "this machine cannot answer agents' prompts")
		}
		return struct{}{}, a.Decide(ctx, in)
	case CallPeek:
		var in PeekRequest
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, Errorf("bad_request", "%v", err)
		}
		p, ok := local.(PaneControl)
		if !ok {
			return nil, Errorf("unsupported", "this machine cannot read agent screens")
		}
		return p.Peek(ctx, in)
	case CallKeys:
		var in LocalKeys
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, Errorf("bad_request", "%v", err)
		}
		p, ok := local.(PaneControl)
		if !ok {
			return nil, Errorf("unsupported", "this machine cannot send keys to agents")
		}
		return struct{}{}, p.Keys(ctx, in)
	case CallStop, CallStopWorktree:
		var in LocalStop
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		stopper, ok := local.(Stopper)
		if !ok {
			return nil, Errorf("unsupported", "this machine's Context Drop cannot stop agents")
		}
		return stopper.Stop(ctx, in)
	case CallSessions:
		var in LocalSessions
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		lister, ok := local.(SessionLister)
		if !ok {
			return nil, Errorf("unsupported", "this machine's Context Drop cannot list its sessions")
		}
		return lister.Sessions(ctx, in)
	}
	return nil, Errorf("unsupported", "this machine's Context Drop does not support %q; update it", name)
}
