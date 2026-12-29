package hires

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/corehost"
)

// A message is parked when nobody can say what became of it: a model request that may have been sent, or a sender
// whose rights could not be confirmed. It is not tried again, which could spend twice, and its conversation waits,
// while the hire's others go on. An owner archives it, which starts that conversation afresh.

var (
	errNotParked   = errors.New("that input is no longer parked or cannot be archived safely")
	errArchiveFull = errors.New("the parked-input archive is full; no input was moved")
)

// runnable are the messages the hire may work on: those of a conversation with a parked message wait.
func (c hire) runnable() []job {
	blocked := map[string]bool{}
	for _, j := range c.Pending {
		if j.Parked {
			if j.Scope == "" {
				return nil
			}
			blocked[j.Scope] = true
		}
	}
	if len(blocked) == 0 {
		return c.Pending
	}
	return slices.DeleteFunc(slices.Clone(c.Pending), func(j job) bool {
		return blocked[j.Scope] || blocked[c.inputScope(j)]
	})
}

// parkedSummary summarizes unresolved parked inputs and whether any parked input still blocks
// its current conversation scope (ActiveScope) vs. belongs only to an earlier superseded scope.
// Callers must have bound scopePolicy via bindPolicy before calling parkedSummary.
func (c hire) parkedSummary() *hireapi.ParkedSummary {
	blocked := map[string]bool{}
	var summary hireapi.ParkedSummary
	var unscoped bool
	for _, j := range c.Pending {
		if !j.Parked {
			continue
		}
		summary.Inputs++
		if summary.OldestAt.IsZero() || (!j.At.IsZero() && j.At.Before(summary.OldestAt)) {
			summary.OldestAt = j.At
		}
		if j.Scope == "" {
			unscoped = true
			summary.ActiveScope = true
			continue
		}
		blocked[j.Scope] = true
		if c.inputScope(j) == j.Scope {
			summary.ActiveScope = true
		}
	}
	if summary.Inputs == 0 {
		return nil
	}
	for _, j := range c.Pending {
		if j.Parked {
			continue
		}
		if unscoped || blocked[j.Scope] || blocked[c.inputScope(j)] {
			summary.Held++
		}
	}
	return &summary
}

func (r *runner) park(j job) error {
	return r.updateHosted(context.Background(), r.curToken(), false, func(c *hire, held corehost.Held) error {
		head := c.turnJob()
		if head == nil || head.ID != j.ID || head.Tries != j.Tries || head.Scope != j.Scope {
			return errNoAgent
		}
		head.Parked, c.Turn = true, ""
		if j.Grant != nil && c.Unsettled == j.ID && c.UnsettledScope == j.Scope && j.Scope != "" {
			c.Unsettled, c.UnsettledScope = "", ""
		}
		return c.closeApp(held, r.org, j, "nobody can say what became of this message, so it is not tried again")
	})
}

// archiveParked takes a parked message off the queue, with those that had joined it, and moves its conversation to
// a new scope.
func (c *hire) archiveParked(id string) error {
	i := slices.IndexFunc(c.Pending, func(p job) bool { return p.ID == id && p.Parked })
	if i < 0 || c.Turn == id {
		return errNotParked
	}
	parked := c.Pending[i]
	if active := c.turnJob(); active != nil && active.Scope == parked.Scope {
		return errNotParked
	}
	var archive, keep []job
	for _, p := range c.Pending {
		if p.ID == id || p.Steer == id {
			archive = append(archive, p)
		} else {
			keep = append(keep, p)
		}
	}
	if len(c.Archived)+len(archive) > maxPending {
		return errArchiveFull
	}
	if parked.Scope != "" {
		if c.ScopeGeneration == nil {
			c.ScopeGeneration = map[string]string{}
		}
		c.ScopeGeneration[parked.Scope] = id
	}
	c.Archived, c.Pending = append(c.Archived, archive...), keep
	if c.Unsettled == id {
		c.Unsettled, c.UnsettledScope = "", ""
	}
	return nil
}

func (e *Ext) handleWebParkedList(w http.ResponseWriter, r *http.Request, caller sdk.WebCaller) {
	c, ok := e.webNamed(w, r, caller)
	if !ok || !webOwner(w, caller) {
		return
	}
	type item struct {
		ID string    `json:"id"`
		At time.Time `json:"at"`
	}
	out := []item{}
	for _, j := range c.Pending {
		if j.Parked {
			out = append(out, item{j.ID, j.At})
		}
	}
	sdk.WriteJSON(w, http.StatusOK, map[string]any{"agent": c.id(caller.Org), "parked": out})
}

func (e *Ext) handleWebArchiveParked(w http.ResponseWriter, r *http.Request, caller sdk.WebCaller) {
	c, ok := e.webNamed(w, r, caller)
	if !ok || !webOwner(w, caller) {
		return
	}
	var in struct {
		Agent, Input string
		Confirm      bool
	}
	if !sdk.Decode(w, r, &in) {
		return
	}
	if in.Agent != c.id(caller.Org) || in.Input == "" || !in.Confirm {
		bad(w, "confirm the exact hire and parked input before opening a fresh conversation")
		return
	}
	err := e.updateInbox(r.Context(), caller.Org, c.Name, func(cur *hire) error {
		if cur.id(caller.Org) != in.Agent {
			return errNotParked
		}
		return cur.archiveParked(in.Input)
	})
	switch {
	case err == nil:
		e.host.Changed(r, caller.Org, caller.Name, "archived a parked input for hire "+c.Name)
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errNotParked), errors.Is(err, errArchiveFull):
		sdk.WriteError(w, http.StatusConflict, "conflict", err.Error())
	default:
		sdk.WriteError(w, http.StatusServiceUnavailable, "unavailable", "could not archive the parked input")
	}
}
