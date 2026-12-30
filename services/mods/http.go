package modsserver

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/mods"
)

// NewHandler returns an HTTP handler exposing the mods service API:
//   - GET /health, GET /healthz (unauthenticated)
//   - POST /v1/{org}/kv (authenticated with the running mod's signed cdx_ token)
//   - service-to-service endpoints under /v1/ (authenticated with X-Mods-Secret)
func NewHandler(svc *Service, log *slog.Logger) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	h := &handler{svc: svc, log: log}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", h.handleHealth)
	mux.HandleFunc("GET /healthz", h.handleHealth)
	mux.HandleFunc("POST /v1/{org}/kv", h.handleKV)

	mux.HandleFunc("POST /v1/describe", h.authed(h.handleDescribe))
	mux.HandleFunc("PUT /v1/orgs/{org}/mods/{name}", h.authed(h.handlePut))
	mux.HandleFunc("PUT /v1/orgs/{org}/mods/{name}/reviewed", h.authed(h.handlePut))
	mux.HandleFunc("POST /v1/orgs/{org}/mods/{name}/panel", h.authed(h.handleCall))
	mux.HandleFunc("GET /v1/orgs/{org}/mods", h.authed(h.handleList))
	mux.HandleFunc("GET /v1/orgs/{org}/mods/{name}", h.authed(h.handleGet))
	mux.HandleFunc("DELETE /v1/orgs/{org}/mods/{name}", h.authed(h.handleDelete))
	mux.HandleFunc("POST /v1/orgs/{org}/mods/{name}/call", h.authed(h.handleCall))
	mux.HandleFunc("DELETE /v1/orgs/{org}", h.authed(h.handleDeleteOrg))
	mux.HandleFunc("GET /v1/orgs/{org}/details", h.authed(h.handleDetails))
	mux.HandleFunc("GET /v1/orgs/{org}/mods/{name}/history", h.authed(h.handleHistory))
	return mux
}

type handler struct {
	svc *Service
	log *slog.Logger
}

func (h *handler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok\n")
}

func (h *handler) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		secret := h.svc.Secret
		got := strings.TrimSpace(r.Header.Get(mods.SecretHeader))
		if secret == "" || subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid mods service secret")
			return
		}
		next(w, r)
	}
}

func (h *handler) handleDescribe(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Source         string            `json:"source"`
		Capabilities   []string          `json:"capabilities"`
		ExtensionTypes map[string]string `json:"extension_types"`
	}
	if !decode(w, r, &in) {
		return
	}
	meta, err := h.svc.Describe(r.Context(), in.Source, in.Capabilities, in.ExtensionTypes)
	if err != nil {
		writeModError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

func (h *handler) handlePut(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Version *time.Time `json:"version"`
		Author  string     `json:"author"`
		Source  string     `json:"source"`
		Meta    mods.Meta  `json:"meta"`
	}
	if !decode(w, r, &in) {
		return
	}
	org := r.PathValue("org")
	name := r.PathValue("name")
	if in.Meta.Name == "" {
		in.Meta.Name = name
	}
	if in.Meta.Name != name {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("mod name %q does not match path %q", in.Meta.Name, name))
		return
	}
	if strings.HasSuffix(r.Pattern, "/reviewed") && in.Version == nil {
		writeError(w, 400, "bad_request", "missing deployment version")
		return
	}
	sum, err := h.svc.put(org, in.Author, in.Source, in.Meta, in.Version)
	if err != nil {
		writeModError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (h *handler) handleList(w http.ResponseWriter, r *http.Request) {
	list, err := h.svc.List(r.Context(), r.PathValue("org"))
	if err != nil {
		writeModError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handler) handleGet(w http.ResponseWriter, r *http.Request) {
	m, src, err := h.svc.Get(r.Context(), r.PathValue("org"), r.PathValue("name"))
	if err != nil {
		writeModError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"mod": m, "source": src})
}

func (h *handler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Delete(r.Context(), r.PathValue("org"), r.PathValue("name")); err != nil {
		writeModError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) handleCall(w http.ResponseWriter, r *http.Request) {
	var in mods.CallRequest
	if !decode(w, r, &in) {
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(h.svc.Timeout + time.Minute))
	if strings.HasSuffix(r.Pattern, "/panel") && in.PanelVersion == "" {
		writeError(w, http.StatusConflict, "conflict", "missing panel version")
		return
	}
	caller := in.Caller
	caller.PanelVersion = in.PanelVersion
	caller.OriginHost = in.OriginHost
	caller.OriginMachine = in.OriginMachine
	caller.BlockedCaps = in.BlockedCaps
	out, err := h.svc.Call(r.Context(), r.PathValue("org"), r.PathValue("name"), in.Input, caller, in.Depth, in.APIBase, in.ExtensionTypes)
	if err != nil {
		writeModError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]json.RawMessage{"output": out})
}

func (h *handler) handleDeleteOrg(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteOrg(r.Context(), r.PathValue("org")); err != nil {
		writeModError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) handleDetails(w http.ResponseWriter, r *http.Request) {
	list, err := h.svc.Details(r.Context(), r.PathValue("org"))
	if err != nil {
		writeModError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handler) handleHistory(w http.ResponseWriter, r *http.Request) {
	hist, err := h.svc.History(r.Context(), r.PathValue("org"), r.PathValue("name"))
	if err != nil {
		writeModError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, hist)
}

// handleKV serves a running mod's own key-value store directly on the mods service, authenticated
// by the mod's signed cdx_ token (not X-Mods-Secret). It verifies the call is still running, the
// mod still exists, and the mod's current can list still includes "kv".
func (h *handler) handleKV(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	g, ok := mods.VerifyGrant(h.svc.Secret, tok, time.Now())
	if !ok || g.Org != r.PathValue("org") || !h.svc.IsCallLive(g.CallID) || g.InstanceID != h.svc.InstanceID {
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid, expired, or ended mod token")
		return
	}
	m, _, err := h.svc.store.Get(g.Org, g.Mod)
	if errors.Is(err, mods.ErrNotFound) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "mod no longer exists")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "could not check mod permissions")
		return
	}
	if m.Revoked || g.Version != m.GrantVersion() || !g.Can["kv"] || !slices.Contains(m.Can, "kv") {
		writeError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("mod %s needs %q in its can list", g.Mod, "kv"))
		return
	}
	var in struct {
		Op       string          `json:"op"`
		Key      string          `json:"key"`
		Value    json.RawMessage `json:"value"`
		Expected json.RawMessage `json:"expected"`
		TTL      *float64        `json:"ttl"` // seconds
		KVList
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Op == "list" {
		page, err := h.svc.ListKV(g, in.KVList)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, page)
		return
	}
	var ttl time.Duration
	if in.TTL != nil {
		if *in.TTL < kvMinTTL.Seconds() || *in.TTL > kvMaxTTL.Seconds() {
			writeError(w, http.StatusBadRequest, "bad_request", "ttl must be 1 second to 10 years, in seconds")
			return
		}
		ttl = time.Duration(*in.TTL * float64(time.Second))
	}
	value, written, err := h.svc.KV(g, in.Op, in.Key, in.Value, in.Expected, ttl)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if value == nil {
		value = json.RawMessage("null")
	}
	writeJSON(w, http.StatusOK, map[string]any{"value": value, "written": written})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	// Room for the largest body: a cas of one value of mods.ValueLimit for another.
	if err := json.NewDecoder(io.LimitReader(r.Body, 3*mods.ValueLimit)).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]*mods.Error{"error": {Code: code, Message: msg}})
}

func writeModError(w http.ResponseWriter, err error) {
	var e *mods.Error
	if errors.As(err, &e) {
		status := map[string]int{
			"conflict":    http.StatusConflict,
			"not_found":   http.StatusNotFound,
			"bad_request": http.StatusBadRequest,
			"mod_failed":  http.StatusUnprocessableEntity,
			"unavailable": http.StatusServiceUnavailable,
		}[e.Code]
		if status == 0 {
			status = http.StatusBadRequest
		}
		writeError(w, status, e.Code, e.Message)
		return
	}
	writeError(w, http.StatusInternalServerError, "failed", err.Error())
}
