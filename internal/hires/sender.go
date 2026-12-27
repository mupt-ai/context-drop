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

const (
	senderPlan     = "@sender"
	maxPaidHistory = 30
	needConsent    = "Send this message from the hire's console and confirm use of your own subscription."
	needPlan       = "Connect a personal subscription serving this model under Credentials, then send again."
)

var errSenderUnavailable = errors.New("could not verify the sender subscription; try again")

type paidHistory struct {
	Since  string   `json:"since"`
	Scopes []string `json:"scopes"`
}

func (c *hire) recordPaidHistory(input job) {
	if input.Grant == nil || input.Grant.Since == "" || input.Requester == "" || input.Scope == "" || input.API != nil {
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
	if len(h.Scopes) > maxPaidHistory {
		h.Scopes = h.Scopes[len(h.Scopes)-maxPaidHistory:]
	}
	c.PaidHistory[input.Requester] = h
}

func (c hire) paidScopes(requester, since string) []string {
	if h := c.PaidHistory[requester]; requester != "" && since != "" && h.Since == since {
		return h.Scopes
	}
	return nil
}

type senderGrant struct {
	Choice Model     `json:"choice"`
	Since  string    `json:"since"`
	At     time.Time `json:"at"`
}

func validSubKey(cr *creds, choice Model) (time.Time, bool) {
	if cr == nil {
		return time.Time{}, false
	}
	k := cr.Keys[choice.slot()]
	if k == nil || k.Provider != choice.Provider || k.Sub == nil || k.Sub.Ended || k.At.IsZero() || !slices.Contains(k.Sub.Models, choice.Model) {
		return time.Time{}, false
	}
	return k.At, true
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
	at, ok := validSubKey(cr, choice)
	if cr == nil || cr.Since == "" || !ok {
		return senderGrant{}, errors.New(needPlan)
	}
	return senderGrant{Choice: choice, Since: cr.Since, At: at}, nil
}

func (st orgState) hasSenderGrant(a hire, j job) bool {
	if a.ModelFrom != senderPlan || a.CreatorEdits || j.Grant == nil || j.Requester == "" || j.Requester == CredsOrg {
		return false
	}
	cr := st.Creds[j.Requester]
	at, ok := validSubKey(cr, j.Grant.Choice)
	return cr != nil && cr.Since == j.Grant.Since && ok && at.Equal(j.Grant.At)
}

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
	if err := e.updateInbox(context.Background(), c.Org, a.Name, func(cur *hire) error {
		if cur.Session != a.Session || cur.thinking() != a.thinking() || !mayMessage(c, *cur) {
			return errNoAgent
		}
		if len(cur.Pending) >= maxPending {
			return errQueueFull
		}
		cur.Pending = append(cur.Pending, j)
		return nil
	}); err != nil {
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
	if err == nil && g != *j.Grant {
		err = errors.New(needPlan)
	}
	return err
}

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

func (r *runner) markSenderTurn(ctx context.Context, j job, attempt int) error {
	same := func(c *hire) bool {
		return c.Turn == j.ID && slices.ContainsFunc(c.Pending, func(p job) bool { return p.ID == j.ID && p.Tries == attempt })
	}
	var fresh bool
	err := r.update(func(c *hire) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fresh = c.Unsettled == ""
		if c.ModelFrom != senderPlan || !same(c) || c.CreatorEdits || (c.Unsettled != "" && c.Unsettled != j.ID) {
			return errors.New("unsettled sender turn")
		}
		c.Unsettled, c.UnsettledScope = j.ID, j.Scope
		return nil
	})
	if err != nil || ctx.Err() == nil {
		return err
	}
	if fresh {
		if undo := r.update(func(c *hire) error {
			if !same(c) || c.Unsettled != j.ID {
				return errNoChange
			}
			c.Unsettled, c.UnsettledScope = "", ""
			return nil
		}); undo != nil {
			return undo
		}
	}
	return ctx.Err()
}

// reconcileSender probes only the journal to settle or clear a terminal unsettled turn.
func (r *runner) reconcileSender(ctx context.Context, st hire, j job, token string) bool {
	probe, cancel := context.WithTimeout(ctx, workerTimeout)
	defer cancel()
	model, _ := r.e.modelOf(st)
	req := map[string]any{"org": r.org, "agent": st.workerKey(), "api": r.e.api(), "token": token,
		"id": st.Unsettled, "scope": st.UnsettledScope, "model": workerModel(model)}
	var res struct{ Status string }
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
