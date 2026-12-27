package hires

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// senderPlan names a policy, never a credential owner. It is fixed for the life
// of a new hire: an existing journal may contain unfinished work.
const senderPlan = "@sender"

// Keep a queued grant through transient infrastructure failures, but never
// give it to a different identity while trying again.
var errSenderUnavailable = errors.New("could not verify the sender subscription; try again")

const needConsent = "Send this message from the hire's console and confirm use of your own subscription."
const needPlan = "Connect a personal subscription serving this model under Credentials, then send again."

// senderGrant belongs to exactly one queued message. At changes on a new sign-in,
// not an automatic refresh. A reconnect or rejoin cannot revive an old grant.
type senderGrant struct {
	Choice Model     `json:"choice"`
	Since  string    `json:"since"`
	At     time.Time `json:"at"`
}

func (e *Ext) senderGrant(ctx context.Context, org string, a hire, user string, choice Model) (senderGrant, error) {
	if !e.SenderPlans || a.ModelFrom != senderPlan || a.CreatorEdits || a.KeySealed != "" || a.Model != (Model{}) || user == "" || user == CredsOrg {
		return senderGrant{}, errors.New(needConsent)
	}
	kinds := e.subKinds(ctx)
	if kinds == nil {
		return senderGrant{}, errSenderUnavailable
	}
	if choice.BaseURL != "" || choice.Model == "" || !slices.ContainsFunc(kinds, func(k SubKind) bool { return k.ID == choice.Provider }) {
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
	if cr == nil || cr.Since == "" {
		return senderGrant{}, errors.New(needPlan)
	}
	k := cr.Keys[choice.slot()]
	if k == nil || k.Provider != choice.Provider || k.Sub == nil || k.Sub.Ended || k.At.IsZero() || !slices.Contains(k.Sub.Models, choice.Model) {
		return senderGrant{}, errors.New(needPlan)
	}
	return senderGrant{Choice: choice, Since: cr.Since, At: k.At}, nil
}

// hasSenderGrant checks durable consent without opening/renewing a payer key.
// The hosting journal transaction also locks and checks membership.
func (st orgState) hasSenderGrant(a hire, j job) bool {
	if a.ModelFrom != senderPlan || a.CreatorEdits || j.Grant == nil || j.Requester == "" || j.Requester == CredsOrg {
		return false
	}
	cr := st.Creds[j.Requester]
	if cr == nil || cr.Since != j.Grant.Since {
		return false
	}
	choice := j.Grant.Choice
	k := cr.Keys[choice.slot()]
	return k != nil && k.Provider == choice.Provider && k.Sub != nil && !k.Sub.Ended && k.At.Equal(j.Grant.At) && slices.Contains(k.Sub.Models, choice.Model)
}

// Only an authenticated person can authorize this one message. In particular,
// Requester on a forwarded tool call or a notification is not consent.
func (e *Ext) sendWithPlan(ctx context.Context, w http.ResponseWriter, c extensionapi.WebCaller, a hire, text string, choice Model, at time.Time) {
	grant, err := e.senderGrant(ctx, c.Org, a, c.UserID, choice)
	if errors.Is(err, errSenderUnavailable) {
		extensionapi.WriteError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		return
	}
	if err != nil {
		bad(w, "%s", err)
		return
	}
	if (choice.Credential != "" || !at.IsZero()) && !grant.At.Equal(at) {
		credsChanged(w, errCredentialChanged)
		return
	}
	now := time.Now().UTC()
	from := pool.LocalSend{From: c.Name + ", in the console, where your answer here is shown to them"}
	j := job{ID: newID(), At: now, Text: heading(from, now) + "\n\n" + text, Requester: c.UserID, Grant: &grant}
	err = e.updateInbox(context.Background(), c.Org, a.Name, func(cur *hire) error {
		if cur.Session != a.Session || cur.thinking() != a.thinking() || !mayMessage(c, *cur) {
			return errNoAgent
		}
		if len(cur.Pending) >= maxPending {
			return errors.New("queue full")
		}
		cur.Pending = append(cur.Pending, j)
		return nil
	})
	if err != nil {
		extensionapi.WriteError(w, http.StatusConflict, "busy", "Could not queue this message. Reload the hire and try again.")
		return
	}
	e.forget(c.Org)
	extensionapi.WriteJSON(w, http.StatusAccepted, map[string]string{"sent": a.Name})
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
func (r *runner) senderConfig(ctx context.Context, a hire, j job) (Model, string, error) {
	if j.Grant == nil || j.API != nil {
		return Model{}, "", errors.New(needConsent)
	}
	if a.Unsettled != "" && a.Unsettled != j.ID {
		return Model{}, "", errors.New("An earlier turn is unresolved. No new subscription can be used on this hire.")
	}
	choice := j.Grant.Choice
	if err := r.checkGrant(ctx, a, j); err != nil {
		return Model{}, "", err
	}
	// Resolve with the same renewal lock as a fixed subscription. The copy points at
	// this sender only for this call, never in persistent state.
	defer r.e.subLock(r.org, j.Requester, choice.slot())()
	ref := a
	ref.ModelFrom, ref.Model = j.Requester, choice
	key, err := r.e.subRenewed(ctx, r.org, ref, true)
	if checkErr := r.checkGrant(ctx, a, j); checkErr != nil {
		return Model{}, "", checkErr
	}
	if err != nil {
		return Model{}, "", errSenderUnavailable
	}
	return Model{Provider: subWorker, Model: choice.Model}, key, nil
}

// The durable worker resumes unfinished work before accepting a new input.
// Do not let a different message pay for such a resume, even after a timeout,
// a server restart or the first sender disconnecting during a retry.
func (r *runner) markSenderTurn(ctx context.Context, j job, attempt int) error {
	current := func(c *hire) bool {
		return c.Turn == j.ID && slices.ContainsFunc(c.Pending, func(p job) bool { return p.ID == j.ID && p.Tries == attempt })
	}
	fresh := false
	err := r.update(func(c *hire) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fresh = c.Unsettled == ""
		if c.ModelFrom != senderPlan || !current(c) || c.CreatorEdits || (c.Unsettled != "" && c.Unsettled != j.ID) {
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

// A restart can lose the worker's acknowledgement even after a durable answer.
// Inspect only the journal, before retry limits and grant checks. Missing or
// nonterminal evidence never authorizes another payer to resume the work.
func (r *runner) reconcileSender(ctx context.Context, st hire, j job, token string) bool {
	probe, cancel := context.WithTimeout(ctx, workerTimeout)
	defer cancel()
	model, _ := r.e.modelOf(st)
	req := map[string]any{"org": r.org, "agent": st.workerKey(), "api": r.e.api(), "token": token, "id": st.Unsettled, "scope": st.UnsettledScope, "model": workerModel(model)}
	var res struct {
		Status string `json:"status"`
	}
	if r.e.worker(probe, "turn/status", req, &res) != nil || (res.Status != "done" && res.Status != "unanswered") {
		return false
	}
	if st.Unsettled == j.ID {
		failed := ""
		if res.Status == "unanswered" {
			failed = "The subscription could not complete this turn."
		}
		with := st.thinking()
		r.finish(ctx, j, failed, &with, true)
		return true
	}
	// A terminal orphan can be forgotten. Never rewrite an older payer's journal.
	if err := r.update(func(c *hire) error {
		input := c.turnJob()
		if c.Unsettled != st.Unsettled || c.UnsettledScope != st.UnsettledScope ||
			input == nil || input.ID != j.ID || input.Tries != j.Tries || input.Scope != j.Scope {
			return errNoAgent
		}
		c.Unsettled, c.UnsettledScope = "", ""
		// No run was sent for this claim. Undo only this increment; the
		// next claim reads current policy without losing earlier attempts.
		input.Tries--
		c.Turn = ""
		return nil
	}); err != nil {
		pause(ctx, r.e.retry())
	}
	return true
}
