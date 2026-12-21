package agents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/devin"
)

// DevinRelay carries a Devin session's answers back to the agent that started it or last wrote to it. A
// Devin session runs in the cloud with no cdrop, so nothing there can message anyone: this machine, which
// holds the way to reach the session, follows it while an answer is awaited (devinRecord.Pending), and when
// the session's turn is done it sends what Devin said to the agent as a message, as if the session had
// answered with `cdrop send`.
type DevinRelay struct {
	NewEnv func() (*Env, error)
	// Deliver sends text to the agent or person to (an ID this machine's org or this machine reaches).
	Deliver func(ctx context.Context, to, from, text string) error
	// Machine is this machine's name in the org, so the answer says how to reach the session from elsewhere.
	Machine string
	Log     *slog.Logger
	// Every is how often awaited sessions are read, ten seconds by default; Within is how long an answer
	// is awaited before it is given up on, a day by default.
	Every, Within time.Duration

	// seen is the answer (its last message's ID and its words) of a session that was found done, which must
	// be found again on the next pass before it is relayed: a session's status can lag a message just sent.
	seen map[string]string
}

// Run relays answers until ctx ends.
func (r *DevinRelay) Run(ctx context.Context) {
	every := r.Every
	if every <= 0 {
		every = 10 * time.Second
	}
	for {
		if err := r.Pass(ctx); err != nil && ctx.Err() == nil {
			r.log().Warn("relaying Devin answers failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (r *DevinRelay) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// A send can arm a new turn while a pass is reading or delivering the previous answer.
func (e *Env) finishDevinReply(rec devinRecord) error {
	return e.updateDevin(rec.ID, func(x *devinRecord) {
		if x.ReplyTo == rec.ReplyTo && x.PendingSince.Equal(rec.PendingSince) {
			x.Pending = false
		}
	})
}

// Pass reads the sessions an answer is awaited from, once, and relays the answers that are ready. With none
// awaited it touches nothing: no Devin CLI runs.
func (r *DevinRelay) Pass(ctx context.Context) error {
	env, err := r.NewEnv()
	if err != nil {
		return err
	}
	records, err := env.devinRecords()
	if err != nil {
		return err
	}
	within := r.Within
	if within <= 0 {
		within = 24 * time.Hour
	}
	var failed []error
	finish := func(rec devinRecord) {
		delete(r.seen, rec.ID)
		if err := env.finishDevinReply(rec); err != nil {
			failed = append(failed, err)
		}
	}
	var awaited []devinRecord
	for _, rec := range records {
		if !rec.Pending || rec.ReplyTo == "" {
			continue
		}
		if time.Since(rec.PendingSince) > within {
			finish(rec)
			continue
		}
		awaited = append(awaited, rec)
	}
	if len(awaited) == 0 {
		return errors.Join(failed...)
	}
	if r.seen == nil {
		r.seen = map[string]string{}
	}
	backend, err := env.devinBackend()
	if err != nil {
		return err
	}
	ids := make([]string, len(awaited))
	for i, rec := range awaited {
		ids[i] = rec.ID
	}
	found, err := backend.Statuses(ctx, ids)
	if err != nil {
		return err
	}
	for _, rec := range awaited {
		l, ok := found[rec.ID]
		switch {
		case !ok && time.Since(rec.Started) < devinListLag:
			continue // too new to be listed yet: its answer is still to come
		case !ok:
			finish(rec) // gone from Devin
			continue
		case l.Err != nil:
			failed = append(failed, l.Err)
			continue
		}
		ended := l.Session.Ended()
		if status := devinStatus(l.Session); !ended && status != StatusIdle {
			delete(r.seen, rec.ID) // still working, or waiting for an approval no one here gives
			continue
		}
		msgs, err := backend.Messages(ctx, rec.ID)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		answer, last := devinAnswer(msgs)
		if len(answer) == 0 {
			delete(r.seen, rec.ID)
			continue // nothing after the last message sent to it yet
		}
		// The answer is known by its last message's ID and its words, so one whose messages carry no ID is
		// still found twice before it goes.
		mark := rec.PendingSince.Format(time.RFC3339Nano) + "\x00" + last + "\x00" + strings.Join(answer, "\x00")
		if prev, ok := r.seen[rec.ID]; !ok || prev != mark {
			r.seen[rec.ID] = mark
			continue
		}
		id := MakeID(Devin, rec.ID)
		if err := r.Deliver(ctx, rec.ReplyTo, "Devin session "+id, r.text(rec, id, answer, ended)); err != nil {
			failed = append(failed, fmt.Errorf("relaying %s to %s: %w", id, rec.ReplyTo, err))
			continue
		}
		finish(rec)
	}
	return errors.Join(failed...)
}

// devinAnswer is what Devin said after the last message sent to the session, and the ID of the last of it.
func devinAnswer(msgs []devin.Message) (answer []string, last string) {
	from := 0
	for i, m := range msgs {
		if m.Source == "user" {
			from = i + 1
		}
	}
	for _, m := range msgs[from:] {
		if m.Source == "devin" && strings.TrimSpace(m.Text) != "" {
			answer, last = append(answer, strings.TrimSpace(m.Text)), m.EventID
		}
	}
	return answer, last
}

func (r *DevinRelay) text(rec devinRecord, id string, answer []string, ended bool) string {
	label := id
	if rec.Name != "" {
		label += " (" + rec.Name + ")"
	}
	reach := id
	if r.Machine != "" {
		reach = r.Machine + "/" + id
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[context-drop] Devin session %s answered:\n\n%s\n\n", label, strings.Join(answer, "\n\n"))
	if ended {
		b.WriteString("That session has ended. ")
	} else {
		fmt.Fprintf(&b, "Write back with: cdrop send %s \"...\". ", reach)
	}
	if rec.URL != "" {
		b.WriteString(rec.URL)
	}
	return strings.TrimSpace(b.String())
}
