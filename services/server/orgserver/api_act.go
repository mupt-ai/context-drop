package orgserver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// The API's calls that do something: message, start, and stop an agent. Each needs a key made for it
// (APIKey.Can), and then the machine decides, as it does for its org's other machines: whose messages it takes
// (local.Shared.Accept) and who starts agents on it (local.Shared.AllowStart). The server vouches for the
// person whose key it is.

const (
	// maxAPIText is the longest message or prompt, in bytes.
	maxAPIText = 256 << 10
	// apiAppear is how long a start waits for the agent it started to be on the org's list.
	apiAppear = 5 * time.Second
	// apiSendKept is how long a message sent with an Idempotency-Key is not sent again.
	apiSendKept = 24 * time.Hour
)

const onceSchema = `
CREATE TABLE IF NOT EXISTS sent_once (
	id TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	text_hash TEXT NOT NULL,
	delivered BOOLEAN NOT NULL DEFAULT FALSE,
	message TEXT NOT NULL DEFAULT '',
	at BIGINT NOT NULL
)`

// sentOnce is the message sent before under an Idempotency-Key: whether it said the same, whether it is known to have
// arrived, and its ID, when it went to one member and was kept.
type sentOnce struct {
	same, delivered bool
	message         string
}

// claimSend takes a message's Idempotency-Key, as id. When it is taken already, mine is false and was is the message
// it was taken by.
func (s *Store) claimSend(id, org, text string) (mine bool, was sentOnce, err error) {
	return s.claimSendHash(id, org, hash(text))
}

func (s *Store) claimSendHash(id, org, textHash string) (mine bool, was sentOnce, err error) {
	res, err := s.db.Exec(`INSERT INTO sent_once (id, org, text_hash, at) VALUES (?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		id, org, textHash, time.Now().UnixMilli())
	if err != nil {
		return false, was, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err == nil, was, err
	}
	var said string
	err = s.db.QueryRow(`SELECT text_hash, delivered, message FROM sent_once WHERE id = ?`, id).Scan(&said, &was.delivered, &was.message)
	was.same = said == textHash
	return false, was, err
}

// apiStarting is the status of an agent that was just started and has not reported one yet.
const apiStarting = "starting"

// apiFail answers a call a machine refused or could not take, with the API's word for why.
func apiFail(w http.ResponseWriter, perr *agentapi.Error) {
	switch perr.Code {
	case "forbidden":
		writeError(w, http.StatusForbidden, "not_allowed", perr.Message)
	case "offline":
		writeError(w, http.StatusServiceUnavailable, "machine_offline", perr.Message)
	case "busy", agentapi.CodeNotAsking, agentapi.CodeUncommitted:
		writeError(w, http.StatusConflict, perr.Code, perr.Message)
	default:
		fail(w, perr)
	}
}

// apiTarget is the agent an API call names in its path, by ID or name, and its session; when there is none, it has
// answered.
func (s *Server) apiTarget(w http.ResponseWriter, r *http.Request, c apiCaller) (a agentapi.Agent, session string, ok bool) {
	list, _, err := s.store.APIAgents(c.org)
	if err != nil {
		storeError(w, err)
		return a, "", false
	}
	if full, _, session, err := s.resolveAgent(c.org, r.PathValue("id")); err == nil {
		if i := slices.IndexFunc(list, func(a agentapi.Agent) bool { return a.ID == full }); i >= 0 {
			return list[i], session, true
		}
	}
	writeError(w, http.StatusNotFound, "not_found", "no agent or hire you can see has this ID or name")
	return a, "", false
}

// apiOrigin is what a machine is told of the person a key belongs to.
func (s *Server) apiOrigin(c apiCaller, machine string) *agentapi.Origin {
	o := &agentapi.Origin{Person: c.name, Owner: c.user, SameOwner: s.store.Owns(c.org, c.user, machine), Human: true}
	if agentapi.IsAgentMachine(machine) {
		o.APIKey = c.key
	}
	return o
}

// keyAuthor is who a call sends as: the person whose key it is, in their own words, or the app that holds a key to
// one hire. A hire may start agents as the person, but only when the key can.
func (s *Server) keyAuthor(r *http.Request, c apiCaller) (author, error) {
	if c.only != "" {
		return author{org: c.org, Member: Member{ID: c.key, Name: c.label, Kind: kindApp}, from: fmt.Sprintf("the app %q", c.label), only: c.only,
			caller: sdk.NewCaller(c.org, "", "", nil), request: r, via: viaCdrop,
			origin: func(string) *agentapi.Origin { return &agentapi.Origin{APIKey: c.key} }}, nil
	}
	a, err := s.personAuthor(r, c.org, c.user)
	a.origin = func(machine string) *agentapi.Origin {
		o := s.apiOrigin(c, machine)
		if agentapi.IsAgentMachine(machine) && c.may(canStart) {
			o.Requester = c.user
		}
		return o
	}
	return a, err
}

// once is a call's Idempotency-Key, which is its key's own, or "".
func (c apiCaller) once(r *http.Request) string {
	if k := r.Header.Get("Idempotency-Key"); k != "" {
		return c.key + "\x00" + k
	}
	return ""
}

// knownDelivery is how a message was delivered as the API documents it, never anything else a daemon says, and why
// it was not the first way only for an agent of the sender's own.
// Missing or unfamiliar metadata does not turn an already delivered message into a failed send.
func knownDelivery(sent agentapi.SendResult, own bool) (method, fallback string) {
	if !sent.Delivered {
		return "", ""
	}
	switch sent.DeliveryMethod {
	case agentapi.DeliveryClaudeTerminal, agentapi.DeliveryClaudePeerSocket, agentapi.DeliveryCodexSteer,
		agentapi.DeliveryCodexQueue, agentapi.DeliveryPiSocket, agentapi.DeliveryPiTerminal,
		agentapi.DeliveryOpenCodeAPI, agentapi.DeliveryAntigravityTerminal, agentapi.DeliveryT3Prompt:
		method = sent.DeliveryMethod
	}
	if !own {
		return method, ""
	}
	switch method {
	case agentapi.DeliveryClaudePeerSocket:
		switch sent.FallbackReason {
		case agentapi.FallbackClaudeNotIdle, agentapi.FallbackClaudeTextNotTypable, agentapi.FallbackClaudeInputUnavailable:
			fallback = sent.FallbackReason
		}
	case agentapi.DeliveryCodexQueue:
		if sent.FallbackReason == agentapi.FallbackCodexSteerUnavailable {
			fallback = sent.FallbackReason
		}
	case agentapi.DeliveryPiTerminal:
		if sent.FallbackReason == agentapi.FallbackPiExtensionUnavailable {
			fallback = sent.FallbackReason
		}
	}
	return method, fallback
}

func (s *Server) recordAPI(r *http.Request, c apiCaller, target, kind string, perr *agentapi.Error) {
	s.recordMessage(r, c.org, c.name, target, kind, perr)
}

// claimOnce takes a message's idempotency key before the message is sent. send is whether to send it: not
// when it arrived already, as message, and it fails when that cannot be ruled out.
func (s *Server) claimOnce(once, org, text string) (send bool, message string, perr *agentapi.Error) {
	return s.claimOnceHash(once, org, hash(text))
}

func (s *Server) claimOnceHash(once, org, textHash string) (send bool, message string, perr *agentapi.Error) {
	mine, was, err := s.store.claimSendHash(once, org, textHash)
	switch {
	case err != nil:
		s.log.Warn("claiming an Idempotency-Key", "err", err)
		return false, "", agentapi.Errorf("unavailable", "the server could not check this Idempotency-Key just now, so nothing was sent; try again")
	case mine:
		return true, "", nil
	case !was.same:
		return false, "", agentapi.Errorf("conflict", "this Idempotency-Key was used for a message that says something else; use a new one for a new message")
	case was.delivered:
		return false, was.message, nil
	}
	return false, "", agentapi.Errorf("unconfirmed", "the first try with this Idempotency-Key is still being delivered, or its machine never answered; look at the agent before sending it again")
}

// settleOnce keeps or frees a claimed key by how its send went; once is empty for a send without one.
func (s *Server) settleOnce(once string, sent []agentapi.SendResult, perr *agentapi.Error) {
	switch {
	case once == "":
	case perr == nil:
		message := ""
		if len(sent) == 1 {
			message = sent[0].Message
		}
		_, _ = s.store.db.Exec(`UPDATE sent_once SET delivered = TRUE, message = ? WHERE id = ?`, message, once)
	// One that timed out may have arrived, so its key stays taken: the same message is not sent twice.
	case perr.Code != "timeout":
		_, _ = s.store.db.Exec(`DELETE FROM sent_once WHERE id = ?`, once)
	}
}

// handleAPIAsk has a copy of an agent answer a question. Its machine takes it as it would a message: the
// copy runs there and reads files, so who may message the agent may ask it.
func (s *Server) handleAPIAsk(w http.ResponseWriter, r *http.Request, c apiCaller) {
	var in struct {
		Question string `json:"question"`
	}
	if !decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Question) == "" || len(in.Question) > maxAPIText || !utf8.ValidString(in.Question) {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("question is what to ask, at most %d KB", maxAPIText>>10))
		return
	}
	a, session, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	if agentapi.IsAgentMachine(a.Machine) {
		writeError(w, http.StatusConflict, "hire", "a hire answers messages, not asks: send it the question")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(agentapi.AskWait + time.Minute))
	describe := s.members(c.org)
	answer, perr := s.ask(r.Context(), c.org, a.Machine, Message{From: describe(c.user), To: describe(a.ID), Text: in.Question, Human: true},
		agentapi.LocalAsk{ID: session, Question: in.Question, From: c.name, Origin: s.apiOrigin(c, a.Machine)})
	s.recordAPI(r, c, a.ID, "ask", perr)
	if perr != nil {
		apiFail(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"answer": answer})
}

// apiStart is what an API call to start an agent says.
type apiStart struct {
	Repo    string `json:"repo"`
	Model   string `json:"model"`
	Prompt  string `json:"prompt"`
	Machine string `json:"machine"`
	Harness string `json:"harness"`
	Path    string `json:"path"`
	Name    string `json:"name"`
	Branch  string `json:"branch"`
	Base    string `json:"base"`
	OpenIn  string `json:"open_in"`
}

// apiOpenIn are where an agent started through the API can open: nobody is at the machine, so only an app
// that sends the prompt itself.
var apiOpenIn = append(slices.Clone(agentapi.Multiplexers), "t3", agentapi.MuxDesktop)

// request is the start as machines take it, or what is wrong with it.
func (in apiStart) request() (agentapi.StartRequest, string) {
	switch {
	case strings.TrimSpace(in.Prompt) == "" || len(in.Prompt) > maxAPIText || !utf8.ValidString(in.Prompt):
		return agentapi.StartRequest{}, fmt.Sprintf("prompt is what the agent is to do, at most %d KB", maxAPIText>>10)
	case !agentapi.ValidMachineName(in.Machine) || agentapi.IsAgentMachine(in.Machine):
		return agentapi.StartRequest{}, "machine is the ID of one of your org's machines"
	case !slices.Contains(agentapi.Kinds, in.Harness):
		return agentapi.StartRequest{}, "harness is one of " + strings.Join(agentapi.Kinds, ", ")
	case !path.IsAbs(in.Path):
		return agentapi.StartRequest{}, "path is a folder on that machine, in full, such as /Users/ada/code/app"
	case in.OpenIn != "" && !slices.Contains(apiOpenIn, in.OpenIn):
		return agentapi.StartRequest{}, "open_in is one of " + strings.Join(apiOpenIn, ", ")
	case !agentapi.StartsUnattended(in.Harness, in.OpenIn, in.Prompt):
		return agentapi.StartRequest{}, "open_in " + in.OpenIn + " starts claude and codex in t3, and codex in desktop"
	case agentapi.LaunchApp(in.OpenIn) != "" && in.Branch != "":
		return agentapi.StartRequest{}, "an agent started in an app takes no branch"
	case in.Base != "" && in.Branch == "":
		return agentapi.StartRequest{}, "base is what a new branch starts from, so it needs a branch"
	}
	req := agentapi.StartRequest{Machine: in.Machine, Kind: in.Harness, Dir: in.Path, Name: in.Name, Prompt: in.Prompt,
		// Whoever may start agents there chose the folder, and nobody is at the terminal to say so again.
		Trust: true, StartOptions: agentapi.StartOptions{In: in.OpenIn}}
	if !agentapi.HasName(req.Name) {
		line, _, _ := strings.Cut(strings.TrimSpace(in.Prompt), "\n")
		req.Name = clip(line, 60)
	}
	if in.Branch != "" {
		req.Worktree = &agentapi.WorktreeSpec{Branch: in.Branch, Base: in.Base}
	}
	return req, ""
}

// apiStart starts an agent, by the fields of apiStart sent.
func (s *Server) apiStart(w http.ResponseWriter, r *http.Request, c apiCaller, fields map[string]any) {
	var in apiStart
	raw, _ := json.Marshal(fields)
	if err := json.Unmarshal(raw, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return
	}
	cloud := in.Machine == "cloud" && s.cloud.Enabled(c.org)
	if cloud {
		in.Harness = cmp.Or(in.Harness, agentapi.Pi)
		in.Path = "/workspace/repo"
	}
	req, wrong := in.request()
	req.Repo, req.Model = in.Repo, in.Model
	if wrong != "" {
		writeError(w, http.StatusBadRequest, "bad_request", wrong)
		return
	}
	if member, err := s.store.Member(c.org, in.Machine); err != nil {
		storeError(w, err)
		return
	} else if !member && !cloud {
		writeError(w, http.StatusNotFound, "not_found", "no machine you can see is named "+in.Machine)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(agentapi.StartWaitFor(0) + time.Minute))
	out, perr := s.startOn(r.Context(), c.org, "", "", c.user, s.apiOrigin(c, in.Machine), req, nil)
	s.recordAPI(r, c, in.Machine, "start", perr)
	if perr != nil {
		apiFail(w, perr)
		return
	}
	var res agentapi.StartResult
	err := json.Unmarshal(out, &res)
	if on, _, ok := agentapi.SplitID(res.ID); cloud && ok && cloudName.MatchString(on) {
		in.Machine = on
		req.Machine = on
	}
	if on, _, ok := agentapi.SplitID(res.ID); err != nil || res.ID != "" && (!ok || on != in.Machine) {
		writeError(w, http.StatusBadGateway, "bad_reply", "the machine's answer could not be read")
		return
	}
	if res.ID == "" {
		msg := "the agent opened on " + in.Machine + " but is not ready: it is waiting for someone at the computer"
		if screen := strings.TrimSpace(res.Screen); screen != "" {
			msg += ". Its screen says:\n" + screen
		}
		writeError(w, http.StatusBadGateway, "not_ready", msg)
		return
	}
	a, err := s.apiStarted(r.Context(), c, res, req)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

// apiStarted is an agent that was just started: as the org lists it, once its machine has reported it, or
// else as it was asked for.
func (s *Server) apiStarted(ctx context.Context, c apiCaller, res agentapi.StartResult, req agentapi.StartRequest) (apiMember, error) {
	as := agentapi.Agent{ID: res.ID, Machine: req.Machine, Kind: req.Kind, Role: agentapi.RoleMain, Name: req.Name, Cwd: cmp.Or(res.Worktree, req.Dir)}
	if res.Mux != "" {
		as.Location = &agentapi.Location{Mux: res.Mux}
	}
	for deadline := time.Now().Add(apiAppear); ; time.Sleep(100 * time.Millisecond) {
		reported, err := s.store.Agents(c.org)
		if err != nil {
			return apiMember{}, err
		}
		here := slices.ContainsFunc(reported, func(a agentapi.Agent) bool { return a.ID == res.ID })
		if !here && time.Now().Before(deadline) && ctx.Err() == nil {
			continue
		}
		list, err := s.apiMembers(c, as)
		if err != nil {
			return apiMember{}, err
		}
		at := slices.IndexFunc(list, func(m apiMember) bool { return m.Name == res.ID })
		if at < 0 {
			return apiMember{}, fmt.Errorf("%s says it started %q, which is no agent's ID", req.Machine, res.ID)
		}
		out := list[at]
		if !here {
			out.Status = apiStarting
		}
		out.Title = req.Name // what its program calls it at first says less
		return out, nil
	}
}

func (s *Server) handleAPIStop(w http.ResponseWriter, r *http.Request, c apiCaller) {
	a, session, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	force := r.URL.Query().Get("force") == "true"
	wait := agentapi.StopWaitFor(nil)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + time.Minute))
	raw, perr := s.callFor(r.Context(), wait, c.org, a.Machine, agentapi.CallStop,
		agentapi.LocalStop{ID: session, RemoveWorktree: true, Force: force, Origin: s.apiOrigin(c, a.Machine)})
	s.recordAPI(r, c, a.ID, "stop", perr)
	if perr != nil {
		switch perr.Code {
		case "busy":
			perr = agentapi.Errorf(perr.Code, "the agent is in the middle of something; add ?force=true to stop it anyway")
		case agentapi.CodeUncommitted:
			perr = agentapi.Errorf(perr.Code, "the agent has work it has not committed; add ?force=true to stop it and throw that work away")
		}
		apiFail(w, perr)
		return
	}
	var res agentapi.StopResult
	if err := json.Unmarshal(raw, &res); err != nil {
		writeError(w, http.StatusBadGateway, "bad_reply", "the machine's answer could not be read")
		return
	}
	if !res.Stopped {
		writeError(w, http.StatusGatewayTimeout, "timeout", "the agent was told to stop but is still running")
		return
	}
	out := map[string]any{"id": r.PathValue("id"), "status": "ended"}
	if res.WorktreeError != "" {
		out["warning"] = "its copy of the repository is still there: " + res.WorktreeError
	}
	writeJSON(w, http.StatusOK, out)
}
