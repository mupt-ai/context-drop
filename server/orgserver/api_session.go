package orgserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/cloudvm"
)

func (s *Server) registerSessionAPI(mux *http.ServeMux) {
	type handler func(http.ResponseWriter, *http.Request, apiCaller)
	for pattern, h := range map[string]handler{
		"GET /members": s.handleAPIMembers, "POST /members": s.handleAPICreate,
		"GET /members/{id}": s.handleAPIMember, "DELETE /members/{id}": s.handleAPIRemove,
		"GET /members/{id}/events": s.handleAPIEvents, "GET /members/{id}/screen": s.handleAPIScreen,
		"POST /members/{id}/steer": s.steerMember, "POST /members/{id}/interrupt": s.interruptMember,
		"POST /members/{id}/decision": s.answerMember,
	} {
		mux.HandleFunc(strings.Replace(pattern, " /", " /api/", 1), s.webAPI(person, func(w http.ResponseWriter, r *http.Request, u webCaller) {
			org, _, ok := s.webOrg(w, r, u)
			if !ok {
				return
			}
			h(w, r, apiCaller{user: u.user.ID, name: u.user.Name, org: org, can: canStart, approve: true})
		}))
	}
	s.api.HandleFunc("POST /v1/members/{id}/interrupt", s.apiAuthed(canStart, s.interruptMember))
	s.api.HandleFunc("POST /v1/members/{id}/steer", s.apiAuthed(canMessage, s.steerMember))
	s.api.HandleFunc("POST /v1/members/{id}/decision", s.apiApproves(s.answerMember))
}

func (s *Server) interruptMember(w http.ResponseWriter, r *http.Request, c apiCaller) {
	a, id, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	perr := s.press(r.Context(), c.org, a.Machine, id, "escape", s.apiOrigin(c, a.Machine))
	s.recordAPI(r, c, a.ID, "interrupt", perr)
	if perr != nil {
		apiFail(w, perr)
		return
	}
	writeJSON(w, 200, map[string]string{"status": "sent"})
}
func (s *Server) steerMember(w http.ResponseWriter, r *http.Request, c apiCaller) {
	a, _, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Text string `json:"text"`
	}
	if !decode(w, r, &in) {
		return
	}
	author, err := s.keyAuthor(r, c)
	if err != nil {
		storeError(w, err)
		return
	}
	sent, perr := s.sendTo(r.Context(), author, a.ID, Message{Text: in.Text}, c.once(r))
	if perr != nil {
		apiFail(w, perr)
		return
	}
	writeJSON(w, 200, sent)
}

func (s *Server) answerMember(w http.ResponseWriter, r *http.Request, c apiCaller) {
	a, id, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	var in struct {
		ID       string `json:"id"`
		Approved *bool  `json:"approved"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !s.store.Owns(c.org, c.user, a.Machine) {
		writeError(w, 403, "not_allowed", "only the owner may decide")
		return
	}
	if in.ID == "" || in.Approved == nil {
		writeError(w, 400, "bad_request", "id and approved required")
		return
	}
	_, perr := s.call(r.Context(), c.org, a.Machine, pool.CallDecide, pool.LocalDecide{ID: id, Asking: in.ID, Allow: *in.Approved, Origin: s.apiOrigin(c, a.Machine)})
	s.recordAPI(r, c, a.ID, "decision", perr)
	if perr != nil {
		apiFail(w, perr)
		return
	}
	writeJSON(w, 200, map[string]bool{"approved": *in.Approved})
}

type cloudView struct {
	Plan    string `json:"plan,omitempty"`
	Diff    string `json:"diff,omitempty"`
	Browser string `json:"browser,omitempty"`
	PR      *struct {
		URL   string `json:"url"`
		Green bool   `json:"green"`
	} `json:"pr,omitempty"`
	Decision *cloudDecision `json:"decision,omitempty"`
}
type cloudDecision struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

func (s *Server) inspectCloud(ctx context.Context, c apiCaller, m apiMember) (v cloudView) {
	machine := m.Agent.Machine
	if s.cloud == nil || m.Status == pool.StatusOffline {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_ = s.cloud.Inspect(ctx, machine, func(ctx context.Context, vm cloudvm.VM) error {
		raw, err := vm.Exec(ctx, []string{"/usr/sbin/runuser", "-u", "pi", "--", "/usr/local/bin/cdrop-inspect"}, nil)
		if err == nil && len(raw) < 2<<20 {
			_ = json.Unmarshal(raw, &v)
		}
		return err
	})
	v.Decision = nil
	if c.approve && m.Status == pool.StatusBlocked {
		raw, perr := s.call(ctx, c.org, machine, pool.CallApprovals, pool.LocalApprovals{Origin: s.apiOrigin(c, machine)})
		var out pool.ApprovalsResult
		if perr == nil && json.Unmarshal(raw, &out) == nil {
			for _, a := range out.Approvals {
				if machine+"/"+a.Session == m.Name {
					v.Decision = &cloudDecision{a.Asking, a.Prompt}
				}
			}
		}
	}
	return
}
func (h host) CloudStart(ctx context.Context, org, user, repo, prompt string) (string, string, error) {
	req := pool.StartRequest{Kind: pool.Pi, Dir: "/workspace/repo", Prompt: prompt, Name: clip(prompt, 60)}
	raw, perr := h.s.launchCloud(ctx, org, user, "", "", req, repo, "")
	if perr != nil {
		return "", "", perr
	}
	var out pool.StartResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", "", err
	}
	req.Machine, _, _ = pool.SplitID(out.ID)
	m, err := h.s.apiStarted(ctx, apiCaller{org: org, user: user, can: canStart}, out, req)
	if err != nil {
		return "", "", err
	}
	return m.ID, cmp.Or(h.s.ConsoleURL, h.s.PublicURL) + "/?org=" + url.QueryEscape(org) + "#agents/cloud/" + m.ID, nil
}

func (h host) ownedCloud(org, user, id string) (apiMember, error) {
	if h.s.store.Role(org, user) == "" {
		return apiMember{}, errors.New("membership required")
	}
	members, err := h.s.apiMembers(apiCaller{org: org, user: user, can: canStart})
	if err != nil {
		return apiMember{}, err
	}
	for _, m := range members {
		if m.ID == id && m.Agent != nil && cloudName.MatchString(m.Agent.Machine) && h.s.store.Owns(org, user, m.Agent.Machine) {
			return m, nil
		}
	}
	return apiMember{}, ErrNotFound
}
func (h host) CloudSteer(ctx context.Context, org, user, id, text string) error {
	m, err := h.ownedCloud(org, user, id)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, "POST", h.s.PublicURL, nil)
	if err != nil {
		return err
	}
	a, err := h.s.personAuthor(r, org, user)
	if err != nil {
		return err
	}
	sent, perr := h.s.sendTo(ctx, a, m.Name, Message{Text: text}, "")
	if perr != nil {
		return perr
	}
	if len(sent.Results) != 1 || !sent.Results[0].Delivered {
		return errors.New("cloud message was not delivered")
	}
	return nil
}
func (h host) CloudStatus(ctx context.Context, org, user, id string) (out sdk.CloudStatus, err error) {
	m, err := h.ownedCloud(org, user, id)
	if errors.Is(err, ErrNotFound) {
		return sdk.CloudStatus{Ended: true}, nil
	}
	if err != nil {
		return out, err
	}
	v := h.s.inspectCloud(ctx, apiCaller{org: org, user: user, approve: true}, m)
	if v.PR != nil {
		out.PRURL, out.Green = v.PR.URL, v.PR.Green
	}
	if v.Decision != nil {
		out.DecisionID = v.Decision.ID
	}
	return out, nil
}
