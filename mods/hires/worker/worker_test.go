package worker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/hires/api"
)

type mockRelay struct {
	t                   *testing.T
	work                api.Work
	claimErr, finishErr error
	calls               int
	got                 api.FinishInput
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
	case api.FinishMethod:
		if m.calls != 2 || json.Unmarshal(in, &m.got) != nil {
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
				if d, ok := ctx.Deadline(); !ok || d.After(work.ExpiresAt) || j != (Job{work.Turn, work.Model, work.Instructions, work.Memory}) {
					t.Fatal("wrong deadline or job", d, j)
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
