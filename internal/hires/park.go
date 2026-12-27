package hires

import (
	"errors"
	"net/http"
	"slices"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

// Parked work stays in Pending, including its linked steering offers. Never
// dispatch a later job from that journal, even across restart or a policy
// change. Preserve FIFO among jobs that are still eligible to run.
func (c hire) runnable() []job {
	if !slices.ContainsFunc(c.Pending, func(j job) bool { return j.Parked }) {
		return c.Pending
	}
	blocked := make(map[string]bool)
	for _, j := range c.Pending {
		if j.Parked {
			if j.Scope == "" {
				return nil
			}
			// Use the journal actually admitted, not one re-derived under a
			// different credential or policy. Restoration still blocks this ID.
			blocked[j.Scope] = true
		}
	}
	var ready []job
	for _, j := range c.Pending {
		if !blocked[j.Scope] && !blocked[c.inputScope(j)] {
			ready = append(ready, j)
		}
	}
	return ready
}

func (r *runner) park(j job) error {
	return r.update(func(c *hire) error {
		head := c.turnJob()
		if head == nil || head.ID != j.ID || head.Tries != j.Tries || head.Scope != j.Scope {
			return errNoAgent
		}
		head.Parked = true
		c.Turn = ""
		// Sender grants have a unique per-input journal. The parked job retains
		// that grant and journal, but neither can follow another payer.
		if j.Grant != nil && c.Unsettled == j.ID && c.UnsettledScope == j.Scope && j.Scope != "" {
			c.Unsettled, c.UnsettledScope = "", ""
		}
		return nil
	})
}

// archiveParked preserves the original input, offers and journal. It does not
// assert that anything was or was not paid or completed. Later inputs use a
// fresh journal and sandbox; the archived inputs are never sent again.
func (c *hire) archiveParked(id string) error {
	var parked *job
	for i := range c.Pending {
		if p := &c.Pending[i]; p.ID == id && p.Parked {
			parked = p
			break
		}
	}
	if parked == nil || c.Turn == id {
		return errNotParked
	}
	if active := c.turnJob(); active != nil && active.Scope == parked.Scope {
		return errNotParked
	}
	var archive []job
	for _, p := range c.Pending {
		if p.ID == id || p.Steer == id {
			archive = append(archive, p)
		}
	}
	if len(c.Archived)+len(archive) > maxPending {
		return errArchiveFull
	}
	if parked.Scope != "" {
		if c.ScopeGeneration == nil {
			c.ScopeGeneration = make(map[string]string)
		}
		c.ScopeGeneration[parked.Scope] = id
	}
	// An in-flight legacy job has no scoped journal to rotate. The shared
	// journal stays read-only and new inputs can only claim nonempty scopes.
	c.Archived = append(c.Archived, archive...)
	c.Pending = slices.DeleteFunc(c.Pending, func(p job) bool { return p.ID == id || p.Steer == id })
	if c.Unsettled == id {
		c.Unsettled, c.UnsettledScope = "", ""
	}
	return nil
}

var (
	errNotParked   = errors.New("that input is no longer parked or cannot be archived safely")
	errArchiveFull = errors.New("the parked-input archive is full; no input was moved")
)

type parkedInput struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
}

func (e *Ext) handleWebParked(w http.ResponseWriter, r *http.Request, caller extensionapi.WebCaller) {
	c, ok := e.webNamed(w, r, caller)
	if !ok || !webMine(w, caller, c) {
		return
	}
	if r.Method == http.MethodGet {
		out := []parkedInput{}
		for _, j := range c.Pending {
			if j.Parked {
				out = append(out, parkedInput{ID: j.ID, At: j.At})
			}
		}
		extensionapi.WriteJSON(w, http.StatusOK, map[string]any{"agent": c.id(caller.Org), "parked": out})
		return
	}
	var in struct {
		Agent   string `json:"agent"`
		Input   string `json:"input"`
		Confirm bool   `json:"confirm"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if in.Agent != c.id(caller.Org) || in.Input == "" || !in.Confirm {
		bad(w, "confirm the exact hire and parked input before opening a fresh conversation")
		return
	}
	err := e.updateInbox(r.Context(), caller.Org, c.Name, func(current *hire) error {
		if current.id(caller.Org) != in.Agent || !mayEdit(caller, *current) {
			return errNotParked
		}
		return current.archiveParked(in.Input)
	})
	switch {
	case err == nil:
		e.host.Changed(r, caller.Org, caller.Name, "archived a parked input for hire "+c.Name)
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errNotParked), errors.Is(err, errArchiveFull):
		extensionapi.WriteError(w, http.StatusConflict, "conflict", err.Error())
	default:
		extensionapi.WriteError(w, http.StatusServiceUnavailable, "unavailable", "could not archive the parked input")
	}
}
