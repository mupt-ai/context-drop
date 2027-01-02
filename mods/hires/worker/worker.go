// Package worker processes one hosted turn at a time through the hires API.
package worker

import (
	"context"
	"errors"
	"strings"
	"time"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires/api"
)

// Job contains only the inputs needed by the runner. The worker retains the
// lease and chooses the destination of the result.
type Job struct {
	Turn         api.Turn
	Model        string
	Instructions string
	Memory       api.Memory
	Tools        *Tools
	Plan         *Plan // Available only for plan: models, scoped to this lease.
}

type Result struct {
	Reply  string
	Memory string // Full replacement for this hire's memory.
}

// Runner must honor cancellation. RunOne discards late results without waiting.
type Runner func(context.Context, Job) (Result, error)

const turnLimit = 10 * time.Minute

// RunOne requires a relay client authenticated as the hire's agent. A runner
// error is terminal for the turn. Cancellation leaves it available for retry
// after lease expiry. The caller owns polling, backoff and client deadlines.
func RunOne(ctx context.Context, client modkit.Invoker, id string, run Runner) (api.Turn, error) {
	if err := ctx.Err(); err != nil {
		return api.Turn{}, err
	}
	if run == nil {
		return api.Turn{}, errors.New("missing hire runner")
	}
	work, err := api.Claim(client, id)
	if err != nil {
		return api.Turn{}, err
	}
	if err := ctx.Err(); err != nil {
		return api.Turn{}, err
	}
	if !time.Now().Before(work.ExpiresAt) {
		return api.Turn{}, context.DeadlineExceeded
	}
	attempt, cancel := context.WithTimeout(ctx, turnLimit)
	defer cancel()
	type outcome struct {
		result Result
		err    error
	}
	done := make(chan outcome, 1)
	var requests chan request
	var tools *Tools
	if len(work.Tools) > 0 {
		requests = make(chan request)
		tools = &Tools{Grants: work.Tools, requests: requests, done: attempt.Done()}
	}
	var completions chan planRequest
	var plan *Plan
	if strings.HasPrefix(work.Model, "plan:") {
		completions = make(chan planRequest)
		plan = &Plan{requests: completions, done: attempt.Done()}
	}
	step := 0
	go func() {
		result, err := run(attempt, Job{
			Turn: work.Turn, Model: work.Model, Instructions: work.Instructions, Memory: work.Memory, Tools: tools, Plan: plan,
		})
		done <- outcome{result, err}
	}()

	// Serialize completion, tools, renew and finish on the caller's invoker.
	// Leave half the lease for relay latency and stop immediately if ownership
	// is uncertain.
	expires := work.ExpiresAt
	timer := time.NewTimer(time.Until(expires) / 2)
	defer timer.Stop()
	var out outcome
wait:
	for {
		select {
		case r := <-completions:
			if attempt.Err() != nil {
				break wait
			}
			text, err := completePlan(client, id, work.Lease, r.messages)
			r.reply <- planResponse{text, err}
			continue
		case r := <-requests:
			if attempt.Err() != nil {
				break wait
			}
			result, err := api.Tool(client, api.ToolInput{ID: id, Lease: work.Lease, Step: step, Method: r.method, Target: r.target, Text: r.text, Poll: r.poll})
			if err == nil && result.Status != "waiting" {
				step++
			}
			r.reply <- response{result, err}
			continue
		case out = <-done:
			break wait
		case <-attempt.Done():
			break wait
		case <-timer.C:
			if attempt.Err() != nil {
				break wait
			}
		}
		renewal, err := api.Renew(client, api.RenewInput{ID: id, Lease: work.Lease})
		if err != nil {
			return api.Turn{}, err
		}
		if !renewal.ExpiresAt.After(expires) || !renewal.ExpiresAt.After(time.Now()) {
			return api.Turn{}, context.DeadlineExceeded
		}
		expires = renewal.ExpiresAt
		timer.Reset(time.Until(expires) / 2)
	}
	if err := ctx.Err(); err != nil {
		return api.Turn{}, err
	}
	if !time.Now().Before(expires) {
		return api.Turn{}, context.DeadlineExceeded
	}
	// The worker's own timeout is terminal. Process shutdown above is retryable.
	if err := attempt.Err(); err != nil {
		out.err = err
	}
	in := api.FinishInput{ID: id, Lease: work.Lease, Failed: out.err != nil}
	if out.err == nil {
		in.Reply, in.Memory = out.result.Reply, out.result.Memory
	}
	turn, err := api.Finish(client, in)
	return turn, errors.Join(out.err, err)
}
