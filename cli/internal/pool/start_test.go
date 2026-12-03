package pool

import (
	"context"
	"testing"
)

type starterStub struct {
	machineStub
	started []LocalStart
}

func (m *starterStub) Start(_ context.Context, in LocalStart) (StartResult, error) {
	m.started = append(m.started, in)
	return StartResult{ID: "laptop/cc-0000000a", Status: "registered"}, nil
}

func TestStartNeedsTheMachineToAllowItAndTakeMessagesFromTheCaller(t *testing.T) {
	ctx := context.Background()
	mine := &Origin{Machine: "desk", SameOwner: true}
	theirs := &Origin{Machine: "other"}
	for _, tc := range []struct {
		name   string
		shared Shared
		origin *Origin
		want   string // error code, or "" for started
	}{
		{"off by default", Shared{Machine: "laptop"}, mine, "forbidden"},
		{"allowed, org", Shared{Machine: "laptop", AllowStart: true}, theirs, ""},
		{"allowed, mine, own machine", Shared{Machine: "laptop", AllowStart: true, Accept: AcceptMine}, mine, ""},
		{"allowed, mine, someone else's", Shared{Machine: "laptop", AllowStart: true, Accept: AcceptMine}, theirs, "forbidden"},
		{"allowed, takes no messages", Shared{Machine: "laptop", AllowStart: true, Accept: AcceptNone}, mine, "forbidden"},
		{"a mod or Slack", Shared{Machine: "laptop", AllowStart: true}, &Origin{}, "forbidden"},
		{"an old server", Shared{Machine: "laptop", AllowStart: true}, nil, "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := &starterStub{}
			tc.shared.Local = local
			_, err := tc.shared.Start(ctx, LocalStart{Kind: "claude", Origin: tc.origin})
			if errCode(err) != tc.want {
				t.Fatalf("Start: %v, want code %q", err, tc.want)
			}
			if started := len(local.started) == 1; started != (tc.want == "") {
				t.Fatalf("started = %d", len(local.started))
			}
		})
	}
}
