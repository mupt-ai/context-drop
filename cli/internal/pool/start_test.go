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

func TestStartTakesOnlyWhoTheMachineAllows(t *testing.T) {
	ctx := context.Background()
	mine := &Origin{Machine: "desk", SameOwner: true, Owner: "u_me"}
	ada := &Origin{Machine: "ada-mbp", Owner: "u_ada"}
	bob := &Origin{Machine: "bob-mbp", Owner: "u_bob"}
	for _, tc := range []struct {
		name   string
		allow  []string
		origin *Origin
		want   string // error code, or "" for started
	}{
		{"nobody by default", nil, mine, "forbidden"},
		{"the org", []string{StartOrg}, bob, ""},
		{"my machines, mine", []string{StartMine}, mine, ""},
		{"my machines, someone else's", []string{StartMine}, ada, "forbidden"},
		{"a person, theirs", []string{"u_ada"}, ada, ""},
		{"a person, someone else's", []string{"u_ada"}, bob, "forbidden"},
		{"a machine, it", []string{"bob-mbp"}, bob, ""},
		{"a machine, another", []string{"bob-mbp"}, ada, "forbidden"},
		{"several", []string{"u_ada", "bob-mbp"}, bob, ""},
		{"a machine named org, it", []string{"machine:org"}, &Origin{Machine: "org"}, ""},
		{"a machine named org, another", []string{"machine:org"}, bob, "forbidden"},
		{"my machines, a machine named mine", []string{StartMine}, &Origin{Machine: "mine"}, "forbidden"},
		{"a mod or Slack", []string{StartOrg}, &Origin{}, "forbidden"},
		{"an old server", []string{StartOrg}, nil, "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := &starterStub{}
			// Who may message the machine has no say: the list alone decides.
			shared := Shared{Local: local, Machine: "laptop", Accept: AcceptNone, AllowStart: tc.allow}
			_, err := shared.Start(ctx, LocalStart{Kind: "claude", Origin: tc.origin})
			if errCode(err) != tc.want {
				t.Fatalf("Start: %v, want code %q", err, tc.want)
			}
			if started := len(local.started) == 1; started != (tc.want == "") {
				t.Fatalf("started = %d", len(local.started))
			}
		})
	}
}
