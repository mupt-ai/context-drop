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
// committed changes and services claims/receipts; it never calls a model or
// waits synchronously for an individual run. The worker chooses when it is
// safe to claim the next context. One FIFO head may be claimed at a time.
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
	headers := http.Header{"X-Agents-Token": {r.e.WorkerToken}}
	if strings.HasSuffix(u.Hostname(), ".run.app") {
		token, err := r.e.identity(ctx, u.Scheme+"://"+u.Host)
		if err != nil {
			return nil, err
		}
		headers.Set("Authorization", "Bearer "+token)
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
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	frames := make(chan workerInputFrame)
	failures := make(chan error, 1)
	go func() {
		for ctx.Err() == nil {
			var frame workerInputFrame
			if err := wsjson.Read(ctx, conn, &frame); err != nil {
				failures <- err
				return
			}
			select {
			case frames <- frame:
			case <-ctx.Done():
				return
			}
		}
	}()
	write := func(frame any) error {
		until, stop := context.WithTimeout(ctx, 15*time.Second)
		defer stop()
		return wsjson.Write(until, conn, frame)
	}
	var running *inputAttempt
	var deadline <-chan time.Time
	var timer *time.Timer
	var announced string
	var sent []string
	handoff := false
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		if running != nil && running.hold != "" {
			r.counted(running.hold, nil, errors.New("run receipt lost"))
		}
	}()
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
		if running == nil {
			if head := st.Pending[0].ID; announced != head {
				if err := write(map[string]any{"type": "available", "id": head}); err != nil {
					return err
				}
				announced = head
			}
		} else {
			j := running.job
			if j.API != nil && st.key(j.API.Key) == nil {
				cancel()
				_ = conn.CloseNow()
				// The worker may already have committed input or side effects. Do
				// not retire its inbox entry without reconciling that journal.
				return errors.New("API key revoked while input is unresolved")
			}
			if st.opensSteering(j.ID) {
				offers, err := r.e.steerOffers(ctx, r.org, r.name, "Bearer "+token, steerSubscription{Turn: j.ID, Have: sent})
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
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
			continue
		case err := <-failures:
			return err
		case <-deadline:
			_ = conn.CloseNow()
			// A lost receipt is not evidence that the primary or its offers
			// were not admitted. Keep their durable association for replay.
			return fmt.Errorf("input timed out after %s; receipt unresolved", r.e.turnTimeout())
		case f := <-frames:
			switch f.Type {
			case "claim":
				if running != nil || f.ID != announced {
					return errors.New("worker claimed an unavailable input")
				}
				tries, state, err := r.started(st.Pending[0])
				if err != nil {
					return err
				}
				if tries == 0 {
					return errNoAgent
				}
				j := *state.turnJob()
				announced = ""
				if state.ModelFrom == senderPlan && state.Unsettled != "" && r.reconcileSender(ctx, state, j, token) {
					if err := write(map[string]string{"type": "skip", "id": j.ID}); err != nil {
						return err
					}
					continue
				}
				var refused string
				var attempt inputAttempt
				// pi owns the model retry budget. A dropped connection alone
				// cannot prove a model call ran or failed.
				if j.Scope == "" {
					refused = "this message started before conversation isolation; please send it again"
				} else {
					prepare, stop := context.WithTimeout(ctx, r.e.turnTimeout())
					attempt, refused, err = r.prepareInput(prepare, j, token)
					stop()
					if err != nil {
						return err
					}
				}
				if refused != "" {
					if tries > 1 {
						// An earlier attempt may have reached pi even if this one
						// cannot start. Fence the old context before another claim.
						return r.park(j)
					}
					r.finish(ctx, j, refused, nil, false)
					if err := write(map[string]string{"type": "skip", "id": j.ID}); err != nil {
						return err
					}
					continue
				}
				// Replay IDs authorize an existing journal admission. They do
				// not prove it happened. Re-push each marked offer after loss;
				// pi accepts its durable input ID at most once.
				running, handoff, sent = &attempt, false, nil
				timer = time.NewTimer(r.e.turnTimeout())
				deadline = timer.C
				if err := write(map[string]any{"type": "run", "input": attempt.request}); err != nil {
					return err
				}
			case "receipt":
				if running == nil || f.ID != running.job.ID || !validReceipt(running.request.Replay, sent, f.Result.Steered) {
					return errors.New("invalid worker receipt")
				}
				if f.Status == http.StatusLocked {
					return r.park(running.job)
				}
				if f.Status != http.StatusOK {
					return fmt.Errorf("worker did not confirm input (%d)", f.Status)
				}
				if running.hold != "" {
					r.counted(running.hold, f.Result.ComputerSeconds, nil)
				}
				failed := oneLine(f.Result.Failed, 300)
				if running.request.SenderPlan && failed != "" {
					failed = "The subscription could not complete this input."
				}
				r.finish(ctx, running.job, failed, &running.with, running.request.SenderPlan, f.Result.Steered...)
				running, deadline = nil, nil
				timer.Stop()
				announced = ""
				r.busyNow(true)
			default:
				return errors.New("unknown worker input frame")
			}
		}
	}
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
