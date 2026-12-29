package hires

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
)

const (
	membershipChanged = "the sender's org membership changed"
	keyRevoked        = "the API key this message came with was revoked"
)

// prepareInput gathers what the worker needs for a turn on j. refused is why the hire does not work on it; err is what
// could not be found out, so it is tried again. A message its sender pays for is marked as the hire's unsettled one
// last, once all else stands.
func (r *runner) prepareInput(ctx context.Context, st hire, j job, token string) (a inputAttempt, refused string, err error) {
	a.job, a.with = j, st.thinking()
	if j.Scope == "" || st.inputScope(j) != j.Scope || (j.Callback != "" && j.CallbackScope != j.Scope) {
		return a, "the input’s authorization context changed", nil
	}
	if ok, err := r.e.currentMember(r.org, j); err != nil {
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
	a.request.Text, a.imported, err = r.withHistory(ctx, st, token, j, a.request.Text)
	if err != nil {
		return a, "", err
	}
	if st.Sandbox {
		a.request.Computer, a.hold = r.computer(ctx, st, j, tools)
	}
	a.request.System = systemPrompt(r.org, st, a.request.Computer != nil && a.request.Computer.Setup != nil)

	// Holding the computer's time and cloning repositories can take a while: whoever the message is for is checked
	// again, and a hold it no longer needs is let go.
	if refused, err = r.recheck(ctx, st, j, sender); refused != "" || err != nil {
		r.settleComputer(a.hold, new(int64))
		a.hold = ""
		return a, refused, err
	}
	if !sender && j.App == nil {
		for _, p := range st.runnable() {
			if p.ID == j.ID {
				continue
			}
			if !st.steered(p) || !steerable(j, p) {
				break
			}
			a.request.Replay = append(a.request.Replay, p.ID)
		}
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
		if ok, err := r.e.currentMember(r.org, j); err != nil {
			return "", err
		} else if !ok {
			return membershipChanged, nil
		}
	}
	return "", nil
}

// computer is the hire's computer for one message, with the hold on its time where the org is billed for it.
// Without a key for it the computer's tools fail, and tell the model why.
func (r *runner) computer(ctx context.Context, st hire, j job, tools []string) (spec *computerSpec, hold string) {
	key, err := r.e.e2bKey(r.org, st)
	if err != nil {
		return &computerSpec{Error: err.Error()}, ""
	}
	if !st.ownE2B() && r.e.Computers != nil {
		hold = holdID(r.org, st.workerKey(), j.ID, j.Tries)
		if err := r.e.Computers.Hold(ctx, r.org, hold); err != nil {
			r.log().Info("hire: its computer was refused", "why", err)
			return &computerSpec{Error: err.Error()}, ""
		}
	}
	spec = &computerSpec{Key: key, Template: r.e.E2BTemplate, Metered: hold != ""}
	usesComputer := slices.ContainsFunc(tools, func(t string) bool { return slices.Contains(sandboxTools, t) })
	if connected, _ := r.e.host.RepoConnected(r.org); !connected || j.App != nil || len(st.Repos) == 0 || !usesComputer {
		return spec, hold
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if spec.Setup, err = r.e.host.RepoSetup(ctx, r.org, st.workerKey()+"/scope/"+j.Scope, st.Repos); err != nil {
		spec.Setup = nil
		r.log().Warn("repository clone unavailable", "err", err)
	}
	return spec, hold
}

// settleComputer settles a message's computer time at what the worker said it ran, or charges it in full when the
// worker said nothing, as when it failed or the message was cut off. With no hold there is nothing to count.
func (r *runner) settleComputer(hold string, seconds *int64) {
	if hold == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var err error
	if seconds != nil && *seconds >= 0 {
		err = r.e.Computers.Settle(ctx, r.org, hold, *seconds)
	} else {
		err = r.e.Computers.Charge(ctx, r.org, hold)
	}
	if err != nil {
		r.log().Warn("hire: its computer time was not counted", "hold", hold, "err", err)
	}
}

// holdID names one try of a message's computer time: each try is held, and billed, once.
func holdID(org, agent, job string, try int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d", org, agent, job, try)))
	return "m" + hex.EncodeToString(sum[:20])
}
