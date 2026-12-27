package pool

import (
	"context"
	"encoding/json"
	"errors"
)

// Local is this machine's side of the pool: what the daemon reports and the
// calls it answers.
type Local interface {
	Agents(ctx context.Context) ([]Agent, error)
	Read(ctx context.Context, in LocalRead) (ReadResult, error)
	Send(ctx context.Context, in LocalSend) (SendResult, error)
	Ask(ctx context.Context, in LocalAsk) (AskResult, error)
	Seen(ctx context.Context, in LocalSeen) (SeenResult, error)
}

// AsError turns any error into a wire Error.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: "failed", Message: err.Error()}
}

// HireStarter is a Local that takes the starts a hire makes within the scope its owner approved.
type HireStarter interface {
	StartHire(context.Context, LocalStart) (StartResult, error)
	HireStartsIn(context.Context, LocalStartsIn) (StartPlace, error)
	HireSessions(context.Context, LocalSessions) (SessionsResult, error)
}

// Dispatch answers one call the server relays to a machine.
func Dispatch(ctx context.Context, local Local, name string, input json.RawMessage) (any, error) {
	switch name {
	case "read":
		return call(ctx, local, name, input, Local.Read)
	case "send":
		return call(ctx, local, name, input, Local.Send)
	case "ask":
		return call(ctx, local, name, input, Local.Ask)
	case "seen":
		return call(ctx, local, name, input, Local.Seen)
	case CallHireStart:
		return call(ctx, local, name, input, HireStarter.StartHire)
	case CallHireStartsIn:
		return call(ctx, local, name, input, HireStarter.HireStartsIn)
	case CallHireSessions:
		return call(ctx, local, name, input, HireStarter.HireSessions)
	case CallStart:
		return call(ctx, local, name, input, Starter.Start)
	case CallStartsIn:
		return call(ctx, local, name, input, StartPlacer.StartsIn)
	case CallStop:
		return call(ctx, local, name, input, Stopper.Stop)
	case CallSessions:
		return call(ctx, local, name, input, SessionLister.Sessions)
	case CallEvents:
		return call(ctx, local, name, input, EventReader.Events)
	case CallApprovals:
		return call(ctx, local, name, input, Approver.Approvals)
	case CallDecide:
		return call(ctx, local, name, input, func(a Approver, ctx context.Context, in LocalDecide) (struct{}, error) {
			return struct{}{}, a.Decide(ctx, in)
		})
	case CallPeek:
		return call(ctx, local, name, input, PaneControl.Peek)
	case CallKeys:
		return call(ctx, local, name, input, func(p PaneControl, ctx context.Context, in LocalKeys) (struct{}, error) {
			return struct{}{}, p.Keys(ctx, in)
		})
	}
	return nil, cannotAnswer(name)
}

// cannotAnswer refuses a call the machine has no way to answer: a hire's has no terminal, say.
func cannotAnswer(name string) error {
	return Errorf("unsupported", "this machine cannot answer %q", name)
}

// call decodes a call's input and has local answer it with do, a method of the interface Part.
func call[Part, In, Out any](ctx context.Context, local Local, name string, input json.RawMessage, do func(Part, context.Context, In) (Out, error)) (any, error) {
	part, ok := local.(Part)
	if !ok {
		return nil, cannotAnswer(name)
	}
	var in In
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, Errorf("bad_request", "%v", err)
	}
	return do(part, ctx, in)
}
