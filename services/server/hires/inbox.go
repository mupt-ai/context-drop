package hires

import (
	"cmp"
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
	By     sentBy      `json:"by"`
}

// sentBy is whose message it is, which the worker keeps with it in the log, for the model never to see: it tells whose
// reading of the log it belongs in (see transcript.go).
type sentBy struct {
	Person string `json:"person,omitempty"`
	Since  string `json:"since,omitempty"`
	Sender string `json:"sender,omitempty"`
	// To is the chat it was sent in, or answers.
	To string `json:"to,omitempty"`
	// For is whom a report is for, where Person is who the agent is of.
	For *asker `json:"for,omitempty"`
}

// inputAttempt is one start of a turn on a message.
type inputAttempt struct {
	job     job
	request turnRequest
	with    thinking // what the hire thinks with for it
	hold    string   // the hold on its computer's time, where the org is billed for it
	older   *olderChats
}

// workerInputFrame is the worker's receipt for a turn.
type workerInputFrame struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Status int    `json:"status,omitempty"`
	Result struct {
		Steered []string `json:"accepted"`
		Failed  string   `json:"failed"`
		// BroughtIn confirms that the old chats the turn came with are in the log.
		BroughtIn bool `json:"brought_in"`
		// ComputerSeconds is how long a metered computer ran for the turn.
		ComputerSeconds *int64 `json:"computer_seconds"`
	} `json:"result"`
}

// inboxTopic is signalled when a hire has a new message, or lost what one of its messages needs.
func inboxTopic(org, name string) string { return "hires/" + org + "/" + name }

// input is a message with the files it came with.
func (r *runner) input(ctx context.Context, j job) inputSpec {
	name := ""
	if j.For != nil && j.Address == "console" {
		name, _, _, _ = r.e.host.Member(r.org, j.For.Person)
	}
	s := inputSpec{ID: j.ID, Text: j.reportHeader(name) + j.Prefix + j.Text, By: sentBy{Person: j.Requester, Since: j.MemberSince, Sender: j.Sender, To: j.Address, For: j.For}}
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
	// A message that joins has as long from then as it would on a turn of its own, up to twice the time in all.
	limit := r.e.turnTimeout()
	ctx, cancel := context.WithDeadline(parent, time.Now().Add(2*limit))
	defer cancel()
	ctx, cutOff := context.WithCancelCause(ctx)
	timer := time.AfterFunc(limit, func() { cutOff(context.DeadlineExceeded) })
	defer timer.Stop()
	settled := false
	defer func() {
		if !settled {
			r.settleComputer(a.hold, nil)
		}
	}()
	receipt, sent, err := r.runTurn(ctx, token, conn, wake, a, func() { timer.Reset(limit) })
	if err != nil {
		return cmp.Or(context.Cause(ctx), err)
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
	r.finish(parent, j, turnResult{failed: failed, with: &a.with, confirmedSender: a.request.SenderPlan, steered: receipt.Result.Steered, older: a.older, broughtIn: receipt.Result.BroughtIn})
	r.busyNow(true)
	return nil
}

// runTurn sends the worker a turn and then, each time the hire is signalled, the messages that may join it, until the
// worker answers: with its receipt, and the messages it was offered. It calls joined when it offers any, and stops when
// the hire is no longer this server's, or no longer on the turn.
func (r *runner) runTurn(ctx context.Context, token string, conn *websocket.Conn, wake <-chan struct{}, a inputAttempt, joined func()) (workerInputFrame, []string, error) {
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
	for {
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
		if len(offers) > 0 {
			joined()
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

// validReceipt reports whether joined, the messages the worker says joined a turn, are among those it was told of,
// each once.
func validReceipt(replay, sent, joined []string) bool {
	seen := map[string]bool{}
	for _, id := range joined {
		if seen[id] || !slices.Contains(replay, id) && !slices.Contains(sent, id) {
			return false
		}
		seen[id] = true
	}
	return true
}
