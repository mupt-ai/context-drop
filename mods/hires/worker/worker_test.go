package worker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"contextdrop.dev/context-drop/mods/hires/api"
)

type mockRelay struct {
	t                             *testing.T
	work                          api.Work
	claimErr, finishErr, renewErr error
	renewals                      int
	calls                         int
	got                           api.FinishInput
}

func (m *mockRelay) Invoke(name string, in json.RawMessage) (json.RawMessage, error) {
	m.t.Helper()
	m.calls++
	switch name {
	case api.ClaimMethod:
		var target api.ByID
		if m.calls != 1 || json.Unmarshal(in, &target) != nil || target.ID != m.work.Turn.ID {
			m.t.Fatalf("unexpected claim %s", in)
		}
		if m.claimErr != nil {
			return nil, m.claimErr
		}
		return json.Marshal(m.work)
	case api.RenewMethod:
		var target api.RenewInput
		if json.Unmarshal(in, &target) != nil || target.ID != m.work.Turn.ID || target.Lease != m.work.Lease || !time.Now().Before(m.work.ExpiresAt) {
			m.t.Fatalf("invalid renewal %s", in)
		}
		m.renewals++
		if m.renewErr != nil {
			return nil, m.renewErr
		}
		m.work.ExpiresAt = time.Now().Add(2 * time.Minute)
		return json.Marshal(api.Renewal{ExpiresAt: m.work.ExpiresAt})
	case api.FinishMethod:
		if m.calls != 2+m.renewals || json.Unmarshal(in, &m.got) != nil {
			m.t.Fatalf("unexpected finish %s", in)
		}
		if m.finishErr != nil {
			return nil, m.finishErr
		}
		turn := m.work.Turn
		turn.Status, turn.Reply = "completed", m.got.Reply
		if m.got.Failed {
			turn.Status = "failed"
		}
		return json.Marshal(turn)
	default:
		m.t.Fatal(name)
		return nil, nil
	}
}

func TestRunOne(t *testing.T) {
	unavailable := errors.New("unavailable")
	failure := errors.New("runner failed")
	for _, tc := range []struct {
		name                        string
		claimErr, runErr, finishErr error
		wantStatus                  string
	}{
		{"success", nil, nil, nil, "completed"},
		{"failure", nil, failure, nil, "failed"},
		{"idle", unavailable, nil, nil, ""},
		{"lost lease", nil, nil, unavailable, ""},
		{"failure and lost lease", nil, failure, unavailable, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := api.Work{
				Turn:  api.Turn{ID: "hire", Sequence: 8, Text: "question"},
				Model: "mock", Instructions: "answer", Memory: api.Memory{Revision: 5, Text: "previous"},
				Lease: "attempt", ExpiresAt: time.Now().Add(time.Minute),
			}
			relay := &mockRelay{t: t, work: work, claimErr: tc.claimErr, finishErr: tc.finishErr}
			calls := 0
			turn, err := RunOne(t.Context(), relay, "hire", func(ctx context.Context, j Job) (Result, error) {
				calls++
				if d, ok := ctx.Deadline(); !ok || d.After(time.Now().Add(turnLimit)) || j != (Job{Turn: work.Turn, Model: work.Model, Instructions: work.Instructions, Memory: work.Memory}) {
					t.Error("wrong deadline or job", d, j)
				}
				return Result{"answer", "replacement"}, tc.runErr
			})
			if turn.Status != tc.wantStatus || (err == nil) != (tc.wantStatus == "completed") {
				t.Fatal(turn, err)
			}
			for _, cause := range []error{tc.claimErr, tc.runErr, tc.finishErr} {
				if cause != nil && !errors.Is(err, cause) {
					t.Fatal(err)
				}
			}
			if tc.claimErr != nil {
				if calls != 0 || relay.calls != 1 {
					t.Fatal("ran without lease")
				}
				return
			}
			want := api.FinishInput{ID: "hire", Lease: "attempt", Failed: tc.runErr != nil}
			if !want.Failed {
				want.Reply, want.Memory = "answer", "replacement"
			}
			if calls != 1 || relay.calls != 2 || relay.got != want {
				t.Fatal(calls, relay.calls, relay.got)
			}
		})
	}
}

func TestPlanCannotCompleteOutsideLiveCall(t *testing.T) {
	relay := &mockRelay{t: t, work: api.Work{
		Turn: api.Turn{ID: "hire"}, Model: "plan:00000000-0000-0000-0000-000000000001:fixture",
		Lease: "attempt", ExpiresAt: time.Now().Add(time.Minute),
	}}
	var plan *Plan
	_, err := RunOne(t.Context(), relay, "hire", func(ctx context.Context, j Job) (Result, error) {
		plan = j.Plan
		if plan == nil {
			t.Error("plan model has no completion capability")
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if text, err := plan.Complete(canceled, []Message{{"user", "question"}}); text != "" || !errors.Is(err, context.Canceled) {
			t.Error("canceled completion was not rejected", text, err)
		}
		return Result{"answer", "memory"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if text, err := plan.Complete(ctx, []Message{{"user", "after finish"}}); text != "" || !errors.Is(err, context.Canceled) {
		t.Fatal("completion outlived its lease", text, err)
	}
	if relay.calls != 2 {
		t.Fatal("unexpected relay call outside active completion", relay.calls)
	}
}

func TestCancellationLeavesLeaseForRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := &mockRelay{t: t, work: api.Work{Turn: api.Turn{ID: "hire"}, ExpiresAt: time.Now().Add(time.Minute)}}
	_, err := RunOne(ctx, m, "hire", func(context.Context, Job) (Result, error) {
		cancel()
		return Result{}, context.Canceled
	})
	if !errors.Is(err, context.Canceled) || m.calls != 1 {
		t.Fatal(err, m.calls)
	}
}

func TestLongTurn(t *testing.T) {
	lost := errors.New("lease revoked")
	for _, tc := range []struct {
		name              string
		duration          time.Duration
		renewErr, wantErr error
		status            string
	}{
		{"multiple renewals", 3*time.Minute + time.Second, nil, nil, "completed"},
		{"timeout discards late success", turnLimit + time.Minute, nil, context.DeadlineExceeded, "failed"},
		{"revoked", 3 * time.Minute, lost, lost, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				relay := &mockRelay{t: t, renewErr: tc.renewErr, work: api.Work{Turn: api.Turn{ID: "hire"}, Lease: "token", ExpiresAt: start.Add(2 * time.Minute)}}
				stopped := make(chan struct{})
				turn, err := RunOne(t.Context(), relay, "hire", func(ctx context.Context, _ Job) (Result, error) {
					defer close(stopped)
					time.Sleep(tc.duration)
					if tc.wantErr != nil && ctx.Err() == nil {
						t.Error("runner still active")
					}
					return Result{"answer", "memory"}, nil
				})
				if !errors.Is(err, tc.wantErr) || turn.Status != tc.status || time.Since(start) > turnLimit {
					t.Fatal(turn, err, time.Since(start))
				}
				switch tc.status {
				case "completed":
					if relay.renewals != 3 || relay.got != (api.FinishInput{ID: "hire", Lease: "token", Reply: "answer", Memory: "memory"}) {
						t.Fatal(relay)
					}
				case "failed":
					if time.Since(start) != turnLimit || relay.got != (api.FinishInput{ID: "hire", Lease: "token", Failed: true}) {
						t.Fatal(relay)
					}
				default:
					if relay.calls != 2 || time.Since(start) != time.Minute {
						t.Fatal(relay)
					}
				}
				<-stopped
			})
		})
	}
}
