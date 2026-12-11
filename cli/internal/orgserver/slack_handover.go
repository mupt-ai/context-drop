package orgserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/extensions/slack"
)

// WireSlackCutover configures a CutoverRouter fronting legacy (in-core Slack on the core DB) and
// a standalone context-drop-slack HTTP service at targetURL, enabling per-org zero-interruption
// handover via the admin handover endpoints (/v1/admin/slack/handover/...). Call before Register.
func (s *Server) WireSlackCutover(ctx context.Context, legacy *slack.Ext, targetURL, targetSecret string) error {
	if legacy == nil {
		return errors.New("legacy slack extension is nil")
	}
	if strings.TrimSpace(targetSecret) == "" {
		return errors.New("standalone slack extension requires a signing secret")
	}
	m, err := extensions.FetchManifest(ctx, s.ExtHTTP, targetURL, targetSecret)
	if err != nil {
		return fmt.Errorf("connect standalone slack extension at %s: %w", targetURL, err)
	}
	handoverStore, err := slack.NewHandoverStore(s.store.DB())
	if err != nil {
		return err
	}
	needs := slices.Clone(m.Needs)
	mintHost := func(org string) (string, error) {
		return extensions.SignHostGrant(s.extSigningSecret(), extensions.HostGrant{
			Org:       org,
			Extension: slack.Name,
			Needs:     needs,
			Exp:       time.Now().Add(15 * time.Minute).Unix(),
		})
	}
	remoteBinding := s.newRemoteBinding(targetURL, targetSecret, m, needs)
	remoteExtra := &slack.RemoteServiceClient{
		URL:           targetURL,
		Secret:        targetSecret,
		HostURL:       s.hostBaseURL,
		MintHostToken: mintHost,
		Client:        s.ExtHTTP,
	}
	coord := &slack.HandoverCoordinator{
		Legacy: legacy,
		Target: remoteExtra,
		Store:  handoverStore,
		CoreDB: s.store.DB(),
	}
	router := &slack.CutoverRouter{
		Legacy:      legacy,
		Target:      remoteBinding,
		TargetExtra: remoteExtra,
		Handover:    coord,
	}
	s.Extensions = append(s.Extensions, router)
	s.slackHandover = coord
	return nil
}

func (s *Server) registerSlackHandover(mux *http.ServeMux) {
	if s == nil || s.slackHandover == nil {
		return
	}
	mux.HandleFunc("GET /v1/admin/slack/handover", s.handleSlackHandoverList)
	mux.HandleFunc("GET /v1/admin/slack/handover/{org}", s.handleSlackHandoverStatus)
	mux.HandleFunc("POST /v1/admin/slack/handover/{org}/stage", s.handleSlackHandoverStage)
	mux.HandleFunc("POST /v1/admin/slack/handover/{org}/flip", s.handleSlackHandoverFlip)
	mux.HandleFunc("POST /v1/admin/slack/handover/{org}/confirm", s.handleSlackHandoverConfirm)
	mux.HandleFunc("POST /v1/admin/slack/handover/{org}/rollback", s.handleSlackHandoverRollback)
}

func (s *Server) handleSlackHandoverList(w http.ResponseWriter, r *http.Request) {
	if !s.admin(w, r) {
		return
	}
	list, err := s.slackHandover.Store.List()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if list == nil {
		list = []slack.HandoverRecord{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleSlackHandoverStatus(w http.ResponseWriter, r *http.Request) {
	if !s.admin(w, r) {
		return
	}
	rec, err := s.slackHandover.Status(r.PathValue("org"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleSlackHandoverStage(w http.ResponseWriter, r *http.Request) {
	if !s.admin(w, r) {
		return
	}
	var in struct {
		Reseal *bool `json:"reseal"`
	}
	if !decode(w, r, &in) {
		return
	}
	reseal := true
	if in.Reseal != nil {
		reseal = *in.Reseal
	}
	rec, err := s.slackHandover.Stage(r.Context(), r.PathValue("org"), slack.ImportOptions{Reseal: reseal})
	if err != nil {
		writeSlackHandoverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleSlackHandoverFlip(w http.ResponseWriter, r *http.Request) {
	if !s.admin(w, r) {
		return
	}
	var in struct {
		Reseal *bool `json:"reseal"`
	}
	if !decode(w, r, &in) {
		return
	}
	reseal := true
	if in.Reseal != nil {
		reseal = *in.Reseal
	}
	rec, err := s.slackHandover.Flip(r.Context(), r.PathValue("org"), slack.ImportOptions{Reseal: reseal})
	if err != nil {
		writeSlackHandoverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleSlackHandoverConfirm(w http.ResponseWriter, r *http.Request) {
	if !s.admin(w, r) {
		return
	}
	var in struct {
		PurgeLegacy bool `json:"purge_legacy"`
	}
	if !decode(w, r, &in) {
		return
	}
	rec, vr, err := s.slackHandover.Confirm(r.Context(), r.PathValue("org"), in.PurgeLegacy)
	if err != nil {
		writeSlackHandoverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"record": rec, "verify": vr})
}

func (s *Server) handleSlackHandoverRollback(w http.ResponseWriter, r *http.Request) {
	if !s.admin(w, r) {
		return
	}
	var in struct {
		Force bool `json:"force"`
	}
	if !decode(w, r, &in) {
		return
	}
	rec, err := s.slackHandover.Rollback(r.Context(), r.PathValue("org"), in.Force)
	if err != nil {
		writeSlackHandoverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func writeSlackHandoverError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, slack.ErrSharedApp):
		writeError(w, http.StatusConflict, "shared_app", err.Error())
	case errors.Is(err, slack.ErrConfirmed):
		writeError(w, http.StatusConflict, "confirmed", err.Error())
	default:
		writeError(w, http.StatusBadRequest, "failed", err.Error())
	}
}
