package persistent

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// A persistent agent's picture: the one face it shows people wherever it is, the console's list and page
// first. Whoever changes the agent puts it up or takes it down. An owner of the org gives it to the
// agent's own app at a source, such as its Slack bot, as they change any of the org's apps' icons there;
// nothing gives it to an app by itself. The host keeps the picture, for the agent's instance (see
// instance), so a change sent to an agent that was removed and made again under its name meanwhile is
// refused, and never reaches the new one.

// photoMax is the largest picture taken, in bytes; the page sends a square it has already cropped.
const photoMax = 4 << 20

func (e *Ext) registerPhoto(mux *http.ServeMux, h extensionapi.Host) {
	mux.HandleFunc("PUT /api/agents/{name}/photo", h.Web(e.handleWebSetPhoto))
	mux.HandleFunc("DELETE /api/agents/{name}/photo", h.Web(e.handleWebRemovePhoto))
	mux.HandleFunc("POST /api/agents/{name}/photo/{kind}/{app}", h.Web(e.handleWebPhotoTo))
}

// instance marks one persistent agent apart from any made before or after it under its name: when it was
// made, which nothing changes after. One made before agents kept it has none.
func instance(a persistent) string {
	if a.At.IsZero() {
		return ""
	}
	return a.At.UTC().Format(time.RFC3339Nano)
}

// sameAgent reports whether at, the time the page says the agent was made, is a's.
func sameAgent(at string, a persistent) bool {
	if at == "" || a.At.IsZero() {
		return at == "" && a.At.IsZero()
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	return err == nil && t.Equal(a.At)
}

// photoAgent is the persistent agent a console call about its picture names, when it is still the one the
// page showed (?at=) and the person may change it; otherwise it has answered.
func (e *Ext) photoAgent(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) (persistent, bool) {
	cur, ok := e.webNamed(w, r, c)
	if !ok {
		return cur, false
	}
	if !sameAgent(r.URL.Query().Get("at"), cur) {
		agentChanged(w, cur.Name)
		return cur, false
	}
	return cur, true
}

func agentChanged(w http.ResponseWriter, name string) {
	extensionapi.WriteError(w, http.StatusConflict, "changed", fmt.Sprintf("%s was removed and made again; reload to see the new one", name))
}

// handleWebSetPhoto puts up a persistent agent's picture, in place of any it had.
func (e *Ext) handleWebSetPhoto(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.photoAgent(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, photoMax))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		extensionapi.WriteError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("a picture is at most %d MB", photoMax>>20))
		return
	case err != nil:
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "the picture did not arrive whole")
		return
	}
	if _, err := e.host.SetAgentPhoto(c.Org, cur.Name, instance(cur), raw); err != nil {
		photoError(w, err)
		return
	}
	// Removed while the picture was kept: the picture goes with it, whatever is called that now.
	now, err := e.get(c.Org, cur.Name)
	if err != nil && !errors.Is(err, errNoAgent) {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if err != nil || instance(now) != instance(cur) {
		e.dropPhoto(c.Org, cur)
		agentChanged(w, cur.Name)
		return
	}
	if err := e.host.SyncIdentity(r.Context(), c.Org, cur.id(c.Org)); err != nil {
		e.host.Log().Warn("agent picture sync pending", "org", c.Org, "agent", cur.Name, "err", err)
	}
	e.host.Changed(r, c.Org, c.Name, "persistent agent "+cur.Name+"'s picture")
	e.webAnswer(w, r, c, cur.Name)
}

// handleWebRemovePhoto takes a persistent agent's picture down.
func (e *Ext) handleWebRemovePhoto(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.photoAgent(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	if err := e.host.RemoveAgentPhoto(c.Org, cur.Name, instance(cur)); err != nil {
		photoError(w, err)
		return
	}
	if err := e.host.SyncIdentity(r.Context(), c.Org, cur.id(c.Org)); err != nil {
		e.host.Log().Warn("agent picture sync pending", "org", c.Org, "agent", cur.Name, "err", err)
	}
	e.host.Changed(r, c.Org, c.Name, "persistent agent "+cur.Name+"'s picture")
	e.webAnswer(w, r, c, cur.Name)
}

// handleWebPhotoTo gives the agent's picture to one of its own apps at a source, such as its Slack bot,
// for an owner of the org: the source changes the app with the org's own credentials there.
func (e *Ext) handleWebPhotoTo(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.photoAgent(w, r, c)
	if !ok {
		return
	}
	if c.UserID == "" || !c.Owner {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "only an owner of "+c.Org+" changes the icons of its apps")
		return
	}
	if err := e.host.AgentPhotoTo(r.Context(), r.PathValue("kind"), c.Org, cur.Name, instance(cur), cur.id(c.Org), r.PathValue("app")); err != nil {
		photoError(w, err)
		return
	}
	e.host.Changed(r, c.Org, c.Name, "persistent agent "+cur.Name+"'s icon on "+r.PathValue("kind"))
	e.webAnswer(w, r, c, cur.Name)
}

func photoError(w http.ResponseWriter, err error) {
	var perr *pool.Error
	if errors.As(err, &perr) {
		extensionapi.WriteError(w, extensionapi.StatusFor(perr), perr.Code, perr.Message)
		return
	}
	extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
}

// dropPhoto takes the picture of a persistent agent that is gone down, its own and no other's.
func (e *Ext) dropPhoto(org string, a persistent) {
	if err := e.host.RemoveAgentPhoto(org, a.Name, instance(a)); err != nil {
		e.host.Log().Warn("persistent agent: its picture was not taken down", "org", org, "agent", a.Name, "err", err)
	}
}
