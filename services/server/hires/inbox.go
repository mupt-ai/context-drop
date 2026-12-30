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

// A hire's messages wait on its record (hire.Pending). Whatever adds one signals the server that has the hire, which
// pushes it to the worker over a WebSocket: the first message of a turn with all the turn needs, then those that may
// join it, as they come. The worker answers a turn with one receipt, and only then are its messages off the record.
// A connection that breaks leaves them there: the next one sends the same message, and the worker carries on from the
// conversation's log.

// inputSpec is a message as the worker is given it.
type inputSpec struct {
	ID     string      `json:"id"`
	Text   string      `json:"text"`
	Images []imageSpec `json:"images,omitempty"`
}

// inputAttempt is one start of a turn on a message.
type inputAttempt struct {
	job      job
	request  turnRequest
	with     thinking // what the hire thinks with for it
	hold     string   // the hold on its computer's time, where the org is billed for it
	imported []string // legacy scopes actually imported into request.Text
}

// workerInputFrame is the worker's receipt for a turn.
type workerInputFrame struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Status int    `json:"status,omitempty"`
	Result struct {
		Steered []string `json:"accepted"`
		Failed  string   `json:"failed"`
		// ComputerSeconds is how long a metered computer ran for the turn.
		ComputerSeconds *int64 `json:"computer_seconds"`
	} `json:"result"`
}

// inboxTopic is signalled when a hire has a new message, or lost what one of its messages needs.
func inboxTopic(org, name string) string { return "hires/" + org + "/" + name }

// input is a message with the files it came with.
func (r *runner) input(ctx context.Context, j job) inputSpec {
	s := inputSpec{ID: j.ID, Text: j.Prefix + j.Text}
	if len(j.Files) > 0 {
		var notes []string
		s.Images, notes = r.e.attached(ctx, r.org, r.id(), j)
		s.Text = withNotes(s.Text, notes)
	}
	return s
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
	dial, cancel := context.WithTimeout(ctx, workerTimeout)
	defer cancel()
	conn, _, err := websocket.Dial(dial, u.String(), &websocket.DialOptions{HTTPClient: r.e.httpClient(), HTTPHeader: headers})
	if err == nil {
		conn.SetReadLimit(64 << 10)
	}
	return conn, err
}

func (r *runner) busyNow(busy bool) {
	r.mu.Lock()
	r.busy, r.active = busy, time.Now()
	r.mu.Unlock()
}

// serveInbox gives the worker the hire's messages while this server has it, over one connection at a time, and none
// while nothing waits.
func (r *runner) serveInbox(ctx context.Context, token string, wake <-chan struct{}) {
	for ctx.Err() == nil {
		st, err := r.get()
		if errors.Is(err, errNoAgent) {
			return
		}
		if err != nil {
			pause(ctx, r.e.retry())
			continue
		}
		if !st.hosts(token) {
			return
		}
		busy := len(st.Pending) > 0
		r.busyNow(busy)
		if !busy {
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

// routeInbox works through the messages that wait, a turn at a time, until none does.
func (r *runner) routeInbox(ctx context.Context, token string, conn *websocket.Conn, wake <-chan struct{}) error {
	for {
		state, err := r.claim()
		if err != nil || state.Turn == "" {
			return err
		}
		j := *state.turnJob()
		if state.ModelFrom == senderPlan && state.Unsettled != "" && r.reconcileSender(ctx, state, j, token) {
			continue
		}
		prepare, stop := context.WithTimeout(ctx, r.e.turnTimeout())
		attempt, refused, err := r.prepareInput(prepare, state, j, token)
		stop()
		switch {
		case err != nil:
			return err
		case refused != "" && j.Tries > 1:
			// An earlier start may have done some of it: nobody can say it was refused.
			if err := r.failUncertain(j); err != nil {
				return err
			}
		case refused != "":
			r.finish(ctx, j, turnResult{failed: refused, with: &attempt.with})
		default:
			if err := r.deliver(ctx, token, conn, wake, attempt); err != nil {
				return err
			}
		}
	}
}

// deliver gives the worker a turn, offers it the messages that may join, and finishes it by the worker's receipt.
func (r *runner) deliver(parent context.Context, token string, conn *websocket.Conn, wake <-chan struct{}, a inputAttempt) error {
	ctx, cancel := context.WithTimeout(parent, r.e.turnTimeout())
	defer cancel()
	settled := false
	defer func() {
		if !settled {
			r.settleComputer(a.hold, nil)
		}
	}()
	receipt, sent, err := r.runTurn(ctx, token, conn, wake, a)
	if err != nil {
		return err
	}
	j := a.job
	switch {
	case receipt.Type != "receipt" || receipt.ID != j.ID || !validReceipt(a.request.Replay, sent, receipt.Result.Steered):
		return errors.New("invalid worker receipt")
	case receipt.Status == http.StatusLocked:
		return r.failUncertain(j)
	case receipt.Status != http.StatusOK:
		return fmt.Errorf("worker did not confirm input (%d)", receipt.Status)
	}
	r.settleComputer(a.hold, receipt.Result.ComputerSeconds)
	settled = true
	failed := oneLine(receipt.Result.Failed, 300)
	if a.request.SenderPlan && failed != "" {
		failed = senderTurnFailed
	}
	r.finish(parent, j, turnResult{failed: failed, with: &a.with, confirmedSender: a.request.SenderPlan, steered: receipt.Result.Steered, imported: a.imported})
	r.busyNow(true)
	return nil
}

// runTurn sends the worker a turn and then, each time the hire is signalled, the messages that may join it, until the
// worker answers: with its receipt, and the messages it was offered. It stops when the hire is no longer this server's, or no longer
// on the turn.
func (r *runner) runTurn(ctx context.Context, token string, conn *websocket.Conn, wake <-chan struct{}, a inputAttempt) (workerInputFrame, []string, error) {
	write := func(frame any) error {
		ctx, stop := context.WithTimeout(ctx, 15*time.Second)
		defer stop()
		return wsjson.Write(ctx, conn, frame)
	}
	var none workerInputFrame
	if err := write(map[string]any{"type": "input", "input": a.request}); err != nil {
		return none, nil, err
	}
	var receipt workerInputFrame // the reading goroutine's until it has sent on read
	read := make(chan error, 1)
	go func() { read <- wsjson.Read(ctx, conn, &receipt) }()

	j := a.job
	var sent []string
	for handoff := false; ; {
		st, err := r.get()
		switch {
		case err != nil:
			return none, nil, err
		case !st.hosts(token) || st.Turn != j.ID:
			return none, nil, errNoAgent
		case j.App != nil || j.Grant != nil:
			if ok, err := r.e.mayGoOn(r.org, st, j); err != nil || !ok {
				return none, nil, errors.New("the message's API key or plan was taken away while it is unresolved")
			}
		}
		offers, err := r.steerOffers(ctx, st, token, j.ID, sent)
		if err != nil {
			return none, nil, err
		}
		for _, offer := range offers {
			if err := write(map[string]any{"type": "input", "turn": j.ID, "scope": j.Scope, "input": offer}); err != nil {
				return none, nil, err
			}
			sent = append(sent, offer.ID)
		}
		if !handoff && handoffNeeded(st, j, sent) {
			if err := write(map[string]string{"type": "handoff", "id": j.ID}); err != nil {
				return none, nil, err
			}
			handoff = true
		}
		select {
		case <-ctx.Done():
			return none, nil, ctx.Err()
		case <-wake:
		case err := <-read:
			return receipt, sent, err
		}
	}
}

// handoffNeeded reports whether the next message waiting cannot join the active turn (another scope, or another
// source/callback in the same shared scope): the turn is then to end after its current tools, rather than keep that
// one waiting.
func handoffNeeded(st hire, active job, offered []string) bool {
	for _, next := range st.Pending {
		if next.ID == active.ID || slices.Contains(offered, next.ID) {
			continue
		}
		return active.Scope != st.inputScope(next) || (next.Scope != "" && next.Scope != active.Scope) ||
			(active.Direct && next.Direct && !sameSource(active, next))
	}
	return false
}

// validReceipt reports whether joined, the messages the worker says joined a turn, are among those it was told of,
// in their order.
func validReceipt(replay, sent, joined []string) bool {
	allowed := slices.Clone(replay)
	for _, id := range sent {
		if !slices.Contains(allowed, id) {
			allowed = append(allowed, id)
		}
	}
	return slices.Equal(joined, slices.DeleteFunc(allowed, func(id string) bool { return !slices.Contains(joined, id) }))
}
