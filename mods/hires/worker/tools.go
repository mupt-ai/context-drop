package worker

import (
	"context"
	"errors"
	"time"

	"contextdrop.dev/context-drop/mods/hires/api"
)

// Tools exposes only a turn's allowed operations. The runner never receives
// a bearer, a lease, a generic invoker or control over the step index.
type Tools struct {
	Grants   []api.Grant
	requests chan request
	done     <-chan struct{}
}
type request struct {
	method, target, text string
	poll                 bool
	reply                chan response
}
type response struct {
	result api.Observation
	err    error
}

func (s *Tools) Call(ctx context.Context, method, target, text string) (api.Observation, error) {
	var zero api.Observation
	if s == nil {
		return zero, errors.New("no tools available")
	}
	r := request{method: method, target: target, text: text, reply: make(chan response, 1)}
	for {
		select {
		case <-s.done:
			return zero, context.Canceled
		case <-ctx.Done():
			return zero, ctx.Err()
		case s.requests <- r:
		}
		select {
		case <-s.done:
			return zero, context.Canceled
		case <-ctx.Done():
			return zero, ctx.Err()
		case v := <-r.reply:
			if v.err != nil || v.result.Status != "waiting" {
				return v.result, v.err
			}
		}
		select {
		case <-s.done:
			return zero, context.Canceled
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		r.poll = true
		r.text = ""
	}
}
