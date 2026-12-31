package hires

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
)

type usageWindow struct {
	Minutes     int       `json:"minutes"`
	Utilization float64   `json:"utilization"`
	ResetsAt    time.Time `json:"resets_at"`
}

// Only the authenticated account owner can ask for their own usage. Do not
// infer a payer from a hire name, an org owner role or a connected machine.
func (e *Ext) handleWebSubUsage(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	id, ok := webCreds(w, c, false)
	if !ok {
		return
	}
	slot := r.PathValue("kind")
	defer e.subLock(c.Org, id, slot)()
	st, err := e.all(c.Org)
	if err != nil {
		succeeded(w, err)
		return
	}
	cr, err := e.read(st, c.Org, id)
	if err != nil {
		succeeded(w, err)
		return
	}
	if cr == nil || cr.Keys[slot] == nil || cr.Keys[slot].Sub == nil {
		succeeded(w, errNoCredential)
		return
	}
	k := cr.Keys[slot]
	if !slices.ContainsFunc(e.subKinds(r.Context()), func(p hireapi.SubKind) bool { return p.ID == k.Provider && p.Usage }) {
		bad(w, "this provider does not report usage here")
		return
	}
	if k.Sub.Ended || k.Model.Model == "" {
		bad(w, "sign in to this subscription again")
		return
	}
	model := k.Model
	if slot != k.Provider {
		model.Credential = slot
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	plain, err := e.subRenewed(ctx, c.Org, hire{Model: model, ModelFrom: id, PlanAt: k.At}, false)
	var out struct {
		Windows []usageWindow `json:"windows"`
	}
	if err == nil {
		err = e.worker(ctx, "subscriptions/usage", map[string]json.RawMessage{"credentials": json.RawMessage(plain)}, &out)
	}
	if err != nil {
		sdk.WriteError(w, http.StatusBadGateway, "provider", "could not read this account’s usage; try again or sign in again")
		return
	}
	out.Windows = slices.DeleteFunc(out.Windows, func(window usageWindow) bool {
		return window.Minutes <= 0 || window.Utilization < 0 || window.ResetsAt.Before(time.Now())
	})
	if out.Windows == nil {
		out.Windows = []usageWindow{}
	}
	w.Header().Set("Cache-Control", "no-store")
	sdk.WriteJSON(w, http.StatusOK, out)
}
