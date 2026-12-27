package hires

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// The database owns the inbox and the hosting lease. This connection pushes
// one authorized input, then compatible follow-ups until pi returns a receipt.
type inputAttempt struct {
	job     job
	request turnRequest
	with    thinking
	hold    string
}

type workerInputFrame struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Status int    `json:"status,omitempty"`
	Result struct {
		Steered         []string `json:"steered"`
		Failed          string   `json:"failed"`
		ComputerSeconds *int64   `json:"computer_seconds"`
	} `json:"result"`
}

func (r *runner) connectInbox(ctx context.Context) (*websocket.Conn, error) {
	u, err := url.Parse(strings.TrimRight(r.e.Worker, "/") + "/v1/agent")
	if err != nil {
		return nil, err
	}
	headers, err := r.e.workerHeaders(ctx, u)
	if err != nil {
		return nil, err
	}
	want, cancel := context.WithTimeout(ctx, workerTimeout)
	defer cancel()
	conn, _, err := websocket.Dial(want, u.String(), &websocket.DialOptions{HTTPClient: r.e.httpClient(), HTTPHeader: headers})
	if err == nil {
		conn.SetReadLimit(64 << 10)
	}
	return conn, err
}

func (r *runner) busyNow(busy bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.busy, r.active = busy, time.Now()
}

func (r *runner) serveInbox(ctx context.Context, token string, wake <-chan struct{}) {
	for ctx.Err() == nil {
		st, err := r.get()
		if err != nil || !st.hosts(token) {
			return
		}
		st.Pending = st.runnable()
		r.busyNow(len(st.Pending) > 0)
		if len(st.Pending) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-wake:
				continue
			}
		}
		conn, err := r.connectInbox(ctx)
		if err == nil {
			err = r.routeInbox(ctx, token, conn, wake)
			_ = conn.CloseNow()
		}
		if err != nil && ctx.Err() == nil {
			r.log().Warn("hire: delivery connection stopped", "err", err)
			if !pause(ctx, r.e.retry()) {
				return
			}
		}
	}
}

func (r *runner) routeInbox(ctx context.Context, token string, conn *websocket.Conn, wake <-chan struct{}) error {
	for {
		st, err := r.get()
		if err != nil {
			return err
		}
		if !st.hosts(token) {
			return errNoAgent
		}
		st.Pending = st.runnable()
		if len(st.Pending) == 0 {
			return nil
		}
		tries, state, err := r.started(st.Pending[0])
		if err != nil {
			return err
		}
		if tries == 0 {
			return errNoAgent
		}
		j := *state.turnJob()

		if state.ModelFrom == senderPlan && state.Unsettled != "" && r.reconcileSender(ctx, state, j, token) {
			continue
		}
		// pi owns the model retry budget. A dropped connection alone
		// cannot prove a model call ran or failed.
		prepare, stop := context.WithTimeout(ctx, r.e.turnTimeout())
		attempt, refused, err := r.prepareInput(prepare, j, token)
		stop()
		if err != nil {
			return err
		}
		if refused != "" {
			if tries > 1 {
				// An earlier attempt may have reached pi even if this one
				// cannot start. Fence the old context before the next input.
				return r.park(j)
			}
			r.finish(ctx, j, refused, nil, false)
			continue
		}
		if err := r.deliver(ctx, token, conn, wake, attempt); err != nil {
			return err
		}
	}
}

// One run, zero or more pushes, one receipt. On any transport error leave
// the input and its offers linked in the inbox for journal recovery.
func (r *runner) deliver(parent context.Context, token string, conn *websocket.Conn, wake <-chan struct{}, a inputAttempt) error {
	ctx, cancel := context.WithTimeout(parent, r.e.turnTimeout())
	defer cancel()
	defer func() {
		if a.hold != "" {
			r.counted(a.hold, nil, errors.New("run receipt lost"))
		}
	}()
	write := func(frame any) error {
		until, stop := context.WithTimeout(ctx, 15*time.Second)
		defer stop()
		return wsjson.Write(until, conn, frame)
	}
	if err := write(map[string]any{"type": "run", "input": a.request}); err != nil {
		return err
	}
	var f workerInputFrame
	read := make(chan error, 1)
	go func() { read <- wsjson.Read(ctx, conn, &f) }()

	j := a.job
	var sent []string
	handoff := false
	for {
		st, err := r.get()
		if err != nil {
			return err
		}
		if !st.hosts(token) || st.Turn != j.ID {
			return errNoAgent
		}
		if j.API != nil && st.key(j.API.Key) == nil {
			return errors.New("API key revoked while input is unresolved")
		}
		st.Pending = st.runnable()
		if st.opensSteering(j.ID) {
			offers, err := r.steerOffers(ctx, st, token, j.ID, sent)
			if err != nil {
				return err
			}
			for _, offer := range offers {
				if err := write(map[string]any{"type": "offer", "turn": j.ID, "scope": j.Scope, "input": offer}); err != nil {
					return err
				}
				sent = append(sent, offer.ID)
			}
		}
		// A different authority cannot be installed in this harness. Tell
		// the worker now; pi ends the current run at its next tool boundary.
		if !handoff && handoffNeeded(st, j, sent) {
			if err := write(map[string]string{"type": "handoff", "id": j.ID}); err != nil {
				return err
			}
			handoff = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
			continue
		case err := <-read:
			if err != nil {
				return err
			}
		}
		break
	}
	if f.Type != "receipt" || f.ID != j.ID || !validReceipt(a.request.Replay, sent, f.Result.Steered) {
		return errors.New("invalid worker receipt")
	}
	if f.Status == http.StatusLocked {
		return r.park(j)
	}
	if f.Status != http.StatusOK {
		return fmt.Errorf("worker did not confirm input (%d)", f.Status)
	}
	if a.hold != "" {
		r.counted(a.hold, f.Result.ComputerSeconds, nil)
		a.hold = ""
	}
	failed := oneLine(f.Result.Failed, 300)
	if a.request.SenderPlan && failed != "" {
		failed = "The subscription could not complete this input."
	}
	r.finish(parent, j, failed, &a.with, a.request.SenderPlan, f.Result.Steered...)
	r.busyNow(true)
	return nil
}

// Only the first input not already offered can request a context switch. A
// same-scope input that must run separately cannot stop the current run, nor
// can a different-scope input jump that input in the queue.
func handoffNeeded(st hire, active job, offered []string) bool {
	for _, next := range st.Pending {
		if next.ID == active.ID || slices.Contains(offered, next.ID) {
			continue
		}
		return active.Scope != st.inputScope(next) || (next.Scope != "" && next.Scope != active.Scope)
	}
	return false
}

func validReceipt(replay, sent, joined []string) bool {
	allowed := slices.Clone(replay)
	for _, id := range sent {
		if !slices.Contains(allowed, id) {
			allowed = append(allowed, id)
		}
	}
	return slices.Equal(joined, slices.DeleteFunc(allowed, func(id string) bool { return !slices.Contains(joined, id) }))
}
