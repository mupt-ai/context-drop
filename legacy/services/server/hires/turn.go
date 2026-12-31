package hires

import (
	"context"
	"errors"
	"slices"
	"time"

	"contextdrop.dev/context-drop/legacy/hireapi"
)

const (
	membershipChanged = "the sender's org membership changed"
	keyRevoked        = "the API key this message came with was revoked"
)

// prepareInput gathers what the worker needs for a turn on j. refused is why the hire does not work on it; err is what
// could not be found out, so it is tried again. A message its sender pays for is marked as the hire's unsettled one
// last, once all else stands.
func (r *runner) prepareInput(ctx context.Context, st hire, j job, token string) (a inputAttempt, refused string, err error) {
	if j.Thinks != nil {
		st.think(*j.Thinks)
	}
	a.job, a.with = j, st.thinking()
	if !st.turnScopeValid(j) {
		return a, "the input’s authorization context changed", nil
	}
	if ok, err := r.e.currentSenders(r.org, st, j); err != nil {
		return a, "", err
	} else if !ok && j.App != nil {
		return a, keyRevoked, nil
	} else if !ok {
		return a, membershipChanged, nil
	}
	tools := r.e.turnTools(ctx, r.org, st, j)
	var model hireapi.Model
	var key string
	sender := st.ModelFrom == senderPlan || j.Grant != nil
	if sender {
		model, key, err = r.senderConfig(ctx, st, j)
	} else {
		model, key, err = r.e.config(ctx, r.org, st)
	}
	if err != nil {
		refused, err = refusedFor(ctx, sender, err)
		return a, refused, err
	}
	a.request = turnRequest{
		inputSpec: r.input(ctx, j), Scope: j.Scope, SenderPlan: sender, Org: r.org, Agent: st.workerKey(),
		API: r.e.api(), Token: token, Model: workerModel(model), Key: key, Tools: r.e.toolsFor(ctx, r.org, tools),
	}
	if j.Scope == orgScope && !st.BroughtIn {
		a.older = r.older(ctx, st, token)
		a.request.Older = a.older.lines
	}
	if st.Sandbox {
		a.request.Computer = r.computer(ctx, st, j, tools)
	}
	a.request.System = systemPrompt(r.org, st, a.request.Computer != nil && a.request.Computer.Setup != nil)

	// Recheck the recipient after potentially slow repository setup.
	if refused, err = r.recheck(ctx, st, j, sender); refused != "" || err != nil {
		return a, refused, err
	}
	for _, p := range st.inTurn(j, nil)[1:] {
		a.request.Replay = append(a.request.Replay, p.ID)
	}
	return a, "", nil
}

// refusedFor sorts out why a turn has no model to think with: when the server is stopping, or a sender's sign-in could
// not be verified now, the message is tried again, and anything else is why it is refused.
func refusedFor(ctx context.Context, sender bool, err error) (refused string, _ error) {
	if ctx.Err() != nil || sender && errors.Is(err, errSenderUnavailable) {
		return "", err
	}
	return err.Error(), nil
}

// recheck confirms, just before the worker is given j, that its sender still pays for it or is still in the org.
func (r *runner) recheck(ctx context.Context, st hire, j job, sender bool) (refused string, err error) {
	if sender {
		if err := r.checkGrant(ctx, st, j); err != nil {
			return refusedFor(ctx, sender, err)
		}
		return "", r.markSenderTurn(ctx, j)
	}
	if j.MemberSince != "" && st.Sandbox {
		if ok, err := r.e.currentSenders(r.org, st, j); err != nil {
			return "", err
		} else if !ok {
			return membershipChanged, nil
		}
	}
	return "", nil
}

// computer is the hire's computer for one message.
// Without a key for it the computer's tools fail, and tell the model why.
func (r *runner) computer(ctx context.Context, st hire, j job, tools []string) *computerSpec {
	key, err := r.e.e2bKey(r.org, st)
	if err != nil {
		return &computerSpec{Error: err.Error()}
	}
	spec := &computerSpec{ID: st.computerName(j.Scope), Key: key, Template: r.e.E2BTemplate}
	usesComputer := slices.ContainsFunc(tools, func(t string) bool { return slices.Contains(sandboxTools, t) })
	if connected, _ := r.e.host.RepoConnected(r.org); !connected || j.App != nil || len(st.Repos) == 0 || !usesComputer {
		return spec
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if spec.Setup, err = r.e.host.RepoSetup(ctx, r.org, spec.ID, st.Repos); err != nil {
		spec.Setup = nil
		r.log().Warn("repository clone unavailable", "err", err)
	}
	return spec
}
