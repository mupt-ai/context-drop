package hires

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// senderPlan names a policy, never a credential owner. It is fixed for the life
// of a new hire: an existing journal may contain unfinished work.
const senderPlan = "@sender"

// Keep a queued grant through transient infrastructure failures, but never
// give it to a different identity while trying again.
var errSenderUnavailable = errors.New("could not verify the sender subscription; try again")

const needConsent = "Send this message from the hire's console and confirm use of your own subscription."

// senderTurnFailed is all others are told of why: the provider's words can say whose account it is.
const senderTurnFailed = "The subscription could not complete this turn."

const needPlan = "Connect a personal subscription serving this model under Credentials, then send again."

// senderGrant belongs to exactly one queued message. At changes on a new sign-in,
// not an automatic refresh. A reconnect or rejoin cannot revive an old grant.
type senderGrant struct {
	Choice hireapi.Model `json:"choice"`
	Since  string        `json:"since"`
	At     time.Time     `json:"at"`
}

func (e *Ext) senderGrant(ctx context.Context, org string, a hire, user string, choice hireapi.Model) (senderGrant, error) {
	if !e.SenderPlans || a.ModelFrom != senderPlan || a.KeySealed != "" || a.Model != (hireapi.Model{}) || user == "" || user == hireapi.CredsOrg {
		return senderGrant{}, errors.New(needConsent)
	}
	kinds := e.subKinds(ctx)
	if kinds == nil {
		return senderGrant{}, errSenderUnavailable
	}
	if choice.BaseURL != "" || choice.Model == "" || !slices.ContainsFunc(kinds, func(k hireapi.SubKind) bool { return k.ID == choice.Provider }) {
		return senderGrant{}, errors.New(needPlan)
	}
	st, err := e.all(org)
	if err != nil {
		return senderGrant{}, errSenderUnavailable
	}
	cr, err := e.read(st, org, user)
	if err != nil {
		return senderGrant{}, errSenderUnavailable
	}
	at, ok := planSignIn(cr, choice)
	if !ok || cr.Since == "" {
		return senderGrant{}, errors.New(needPlan)
	}
	return senderGrant{Choice: choice, Since: cr.Since, At: at}, nil
}

// planSignIn is when a person signed in to the subscription choice names, if it serves that model now.
func planSignIn(cr *creds, choice hireapi.Model) (time.Time, bool) {
	if cr == nil {
		return time.Time{}, false
	}
	k := cr.Keys[choice.Slot()]
	if k == nil || k.Provider != choice.Provider || k.Sub == nil || k.Sub.Ended || k.At.IsZero() || !slices.Contains(k.Sub.Models, choice.Model) {
		return time.Time{}, false
	}
	return k.At, true
}

// hasSenderGrant reports whether the sign-in j's sender allowed for it still stands, as st has it.
func (st orgState) hasSenderGrant(a hire, j job) bool {
	if a.ModelFrom != senderPlan || j.Grant == nil || j.Requester == "" || j.Requester == hireapi.CredsOrg {
		return false
	}
	cr := st.Creds[j.Requester]
	at, ok := planSignIn(cr, j.Grant.Choice)
	return ok && cr.Since == j.Grant.Since && at.Equal(j.Grant.At)
}

// maxPaidHistory is how many of the messages a person paid for lately they may read back.
const maxPaidHistory = 30

// paidHistory is the scopes of those messages, for one membership of the org's.
type paidHistory struct {
	Since  string   `json:"since"`
	Scopes []string `json:"scopes"`
}

func (c *hire) recordPaidHistory(input job) {
	if input.Grant == nil || input.Grant.Since == "" || input.Requester == "" || input.Scope == "" || input.App != nil {
		return
	}
	if c.PaidHistory == nil {
		c.PaidHistory = map[string]paidHistory{}
	}
	h := c.PaidHistory[input.Requester]
	if h.Since != input.Grant.Since {
		h = paidHistory{Since: input.Grant.Since}
	}
	h.Scopes = append(h.Scopes, input.Scope)
	h.Scopes = h.Scopes[max(0, len(h.Scopes)-maxPaidHistory):]
	c.PaidHistory[input.Requester] = h
}

func (c hire) paidScopes(requester, since string) []string {
	if h := c.PaidHistory[requester]; requester != "" && since != "" && h.Since == since {
		return h.Scopes
	}
	return nil
}

// Only an authenticated person can authorize this one message. In particular,
// Requester on a forwarded tool call or a notification is not consent.
func (e *Ext) sendWithPlan(ctx context.Context, w http.ResponseWriter, c sdk.WebCaller, a hire, text string, choice hireapi.Model, at time.Time) {
	grant, err := e.senderGrant(ctx, c.Org, a, c.UserID, choice)
	if errors.Is(err, errSenderUnavailable) {
		err = refusal{http.StatusServiceUnavailable, "unavailable", err.Error()}
	} else if err != nil {
		err = refuse("%v", err)
	}
	if !succeeded(w, err) {
		return
	}
	if (choice.Credential != "" || !at.IsZero()) && !grant.At.Equal(at) {
		succeeded(w, errCredentialChanged)
		return
	}
	now := time.Now().UTC()
	from := pool.LocalSend{From: c.Name + ", in the console, where your answer here is shown to them", Origin: &pool.Origin{Human: true}}
	j := job{ID: newID(), At: now, Text: heading(from, now) + "\n\n" + text, Requester: c.UserID, Grant: &grant}
	from.Origin.Message = &sdk.MessageDetails{Source: "web", Sender: c.UserID, Channel: a.id(c.Org), ReplyTo: "console"}
	j.SourceApp = from.Origin.Message.Source
	j.Prefix = messagePrefix(from, j.ID)
	err = e.updateInbox(context.Background(), c.Org, a.Name, func(cur *hire) error {
		if cur.Session != a.Session || cur.thinking() != a.thinking() {
			return errNoAgent
		}
		if len(cur.Pending) >= maxPending {
			return errQueueFull
		}
		cur.Pending = append(cur.Pending, j)
		return nil
	})
	if err != nil {
		sdk.WriteError(w, http.StatusConflict, "busy", "Could not queue this message. Reload the hire and try again.")
		return
	}
	e.host.KeepWords(c.Org, c.UserID, a.id(c.Org), text)
	e.forget(c.Org)
	sdk.WriteJSON(w, http.StatusAccepted, map[string]string{"sent": a.Name})
}

func (r *runner) checkGrant(ctx context.Context, a hire, j job) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g, err := r.e.senderGrant(ctx, r.org, a, j.Requester, j.Grant.Choice)
	if err != nil {
		return err
	}
	if g != *j.Grant {
		return errors.New(needPlan)
	}
	return nil
}

// Each attempt resolves the authenticated sender independently. Never mutate
// the hire, expose the account in shared errors or consult an alternate key.
func (r *runner) senderConfig(ctx context.Context, a hire, j job) (hireapi.Model, string, error) {
	if j.Grant == nil || j.App != nil {
		return hireapi.Model{}, "", errors.New(needConsent)
	}
	if a.Unsettled != "" && a.Unsettled != j.ID {
		return hireapi.Model{}, "", errors.New("An earlier turn is unresolved. No new subscription can be used on this hire.")
	}
	choice := j.Grant.Choice
	if err := r.checkGrant(ctx, a, j); err != nil {
		return hireapi.Model{}, "", err
	}
	// Resolve with the same renewal lock as a fixed subscription. The copy points at
	// this sender only for this call, never in persistent state.
	defer r.e.subLock(r.org, j.Requester, choice.Slot())()
	ref := a
	ref.ModelFrom, ref.Model = j.Requester, choice
	key, err := r.e.subRenewed(ctx, r.org, ref, true)
	if checkErr := r.checkGrant(ctx, a, j); checkErr != nil {
		return hireapi.Model{}, "", checkErr
	}
	if err != nil {
		return hireapi.Model{}, "", errSenderUnavailable
	}
	return hireapi.Model{Provider: subWorker, Model: choice.Model}, key, nil
}

// The durable worker resumes unfinished work before accepting a new input.
// Do not let a different message pay for such a resume, even after a timeout,
// a server restart or the first sender disconnecting during a retry.
func (r *runner) markSenderTurn(ctx context.Context, j job) error {
	current := func(c *hire) bool {
		return c.Turn == j.ID && slices.ContainsFunc(c.Pending, func(p job) bool { return p.ID == j.ID && p.Tries == j.Tries })
	}
	fresh := false
	err := r.update(func(c *hire) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fresh = c.Unsettled == ""
		if c.ModelFrom != senderPlan || !current(c) || (c.Unsettled != "" && c.Unsettled != j.ID) {
			return errors.New("unsettled sender turn")
		}
		c.Unsettled, c.UnsettledScope = j.ID, j.Scope
		return nil
	})
	if err != nil || ctx.Err() == nil {
		return err
	}
	// The deadline passed during the commit, before dispatch. Never clear a
	// previous attempt's uncertain mark, or one inherited by a newer runner.
	if fresh {
		if undo := r.update(func(c *hire) error {
			if current(c) && c.Unsettled == j.ID {
				c.Unsettled, c.UnsettledScope = "", ""
				return nil
			}
			return errNoChange
		}); undo != nil {
			return undo
		}
	}
	return ctx.Err()
}

// reconcileSender settles a sender-paid turn left unsettled, as when a restart lost the worker's receipt after a
// durable answer. It inspects only that turn's journal, before retry limits and grant checks: missing or nonterminal
// evidence never authorizes another payer to resume the work. It reports whether the queue is to be looked at again.
func (r *runner) reconcileSender(ctx context.Context, st hire, j job, token string) bool {
	probe, cancel := context.WithTimeout(ctx, workerTimeout)
	defer cancel()
	model, _ := r.e.modelOf(st)
	req := map[string]any{"org": r.org, "agent": st.workerKey(), "api": r.e.api(), "token": token,
		"id": st.Unsettled, "scope": st.UnsettledScope, "model": workerModel(model)}
	var res struct {
		Status string `json:"status"`
	}
	if r.e.worker(probe, "turn/status", req, &res) != nil || (res.Status != "done" && res.Status != "unanswered") {
		return false
	}
	if st.Unsettled == j.ID {
		with := st.thinking()
		done := turnResult{with: &with, confirmedSender: true}
		if res.Status == "unanswered" {
			done.failed = senderTurnFailed
		}
		r.finish(ctx, j, done)
		return true
	}
	// The unsettled turn is an earlier one, no longer queued. j, which was claimed, is put back to be claimed anew.
	if err := r.update(func(c *hire) error {
		input := c.turnJob()
		if c.Unsettled != st.Unsettled || c.UnsettledScope != st.UnsettledScope ||
			input == nil || input.ID != j.ID || input.Tries != j.Tries || input.Scope != j.Scope {
			return errNoAgent
		}
		c.Unsettled, c.UnsettledScope, c.Turn = "", "", ""
		input.Tries--
		return nil
	}); err != nil {
		pause(ctx, r.e.retry())
	}
	return true
}
