package orgserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// The API's calls that do something: message, start, and stop an agent. Each needs a key made for it
// (APIKey.Can), and then the machine decides, as it does for its org's other machines: whose messages it takes
// (pool.Shared.Accept) and who starts agents on it (pool.Shared.AllowStart). The server vouches for the
// person whose key it is.

const (
	// maxAPIText is the longest message or prompt, in bytes.
	maxAPIText = 256 << 10
	// apiAppear is how long a start waits for the agent it started to be on the org's list.
	apiAppear = 5 * time.Second
	// apiSendKept is how long a message sent with an Idempotency-Key is not sent again.
	apiSendKept = 24 * time.Hour
)

const apiSendSchema = `
CREATE TABLE IF NOT EXISTS api_sends (
	id TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	text_hash TEXT NOT NULL,
	delivered BOOLEAN NOT NULL DEFAULT FALSE,
	at BIGINT NOT NULL
)`

// claimSend takes a message's Idempotency-Key, as id. When it is taken already, mine is false, same says
// whether by a message with this text, and delivered whether that one is known to have arrived.
func (s *Store) claimSend(id, org, text string) (mine, same, delivered bool, err error) {
	res, err := s.db.Exec(`INSERT INTO api_sends (id, org, text_hash, at) VALUES (?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		id, org, hash(text), time.Now().UnixMilli())
	if err != nil {
		return false, false, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err == nil, true, false, err
	}
	var was string
	err = s.db.QueryRow(`SELECT text_hash, delivered FROM api_sends WHERE id = ?`, id).Scan(&was, &delivered)
	return false, was == hash(text), delivered, err
}

// apiStarting is the status of an agent that was just started and has not reported one yet.
const apiStarting = "starting"

// apiFail answers a call a machine refused or could not take.
func apiFail(w http.ResponseWriter, machine string, perr *pool.Error) {
	code := perr.Code
	if code == "forbidden" && strings.HasPrefix(perr.Message, "only a machine in the org can") {
		// What a daemon from before people could start agents says of them.
		code = "unsupported"
	}
	switch code {
	case "forbidden":
		writeError(w, http.StatusForbidden, "not_allowed", perr.Message)
	case "offline":
		writeError(w, http.StatusServiceUnavailable, "machine_offline", machine+" is asleep or disconnected")
	case "unsupported":
		writeError(w, http.StatusConflict, "machine_outdated", machine+" runs a cdrop too old for this; run `cdrop update` on it")
	case pool.CodeNotAsking:
		writeError(w, http.StatusConflict, pool.CodeNotAsking, perr.Message)
	case "busy":
		writeError(w, http.StatusConflict, "busy", "the agent is in the middle of something; add ?force=true to stop it anyway")
	case pool.CodeUncommitted:
		writeError(w, http.StatusConflict, "uncommitted", "the agent has work it has not committed; add ?force=true to stop it and throw that work away")
	default:
		writeError(w, statusFor(perr), perr.Code, perr.Message)
	}
}

// apiTarget finds the agent an API call names by its ID, and the person making it.
func (s *Server) apiTarget(w http.ResponseWriter, r *http.Request, c apiCaller) (a pool.Agent, session string, ok bool) {
	list, ids, err := s.store.APIAgents(c.org)
	if err != nil {
		storeError(w, err)
		return a, "", false
	}
	for _, a := range list {
		if ids[a.ID] == r.PathValue("id") {
			_, session, _ := pool.SplitID(a.ID)
			return a, session, true
		}
	}
	writeError(w, http.StatusNotFound, "not_found", "no agent you can see has this ID")
	return a, "", false
}

// apiOrigin is what a machine is told of the person a key belongs to.
func (s *Server) apiOrigin(c apiCaller, machine string) *pool.Origin {
	origin := &pool.Origin{Person: c.name, Owner: c.user, SameOwner: s.store.Owns(c.org, c.user, machine)}
	if pool.IsAgentMachine(machine) {
		origin.APIKey = c.key
	}
	return origin
}

func (s *Server) handleAPIMessage(w http.ResponseWriter, r *http.Request, c apiCaller) {
	var in struct {
		Text string `json:"text"`
	}
	if !decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Text) == "" || len(in.Text) > maxAPIText || !utf8.ValidString(in.Text) {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("text is the message, at most %d KB", maxAPIText>>10))
		return
	}
	a, session, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	id := r.PathValue("id")
	once := ""
	if k := r.Header.Get("Idempotency-Key"); k != "" {
		once = hash(c.key + "\x00" + id + "\x00" + k)
		switch send, status, code, message := s.claimOnce(once, c.org, in.Text); {
		case send:
		case status == 0:
			writeJSON(w, http.StatusOK, map[string]any{"agent": id, "status": "delivered", "duplicate": true})
			return
		default:
			writeError(w, status, code, message)
			return
		}
	}
	// No name to say it is from: the agent sees the person's words as they wrote them.
	msg := pool.LocalSend{ID: session, Text: in.Text, AsPerson: true, ReportDelivery: true, Origin: s.apiOrigin(c, a.Machine)}
	if pool.IsAgentMachine(a.Machine) {
		// A hire answers many people, so it is told who this is.
		msg.From = c.name
		// And may start agents as them, which only a key that can start lets it do.
		if c.can == canStart {
			msg.Origin.Requester = c.user
		}
	}
	raw, perr := s.call(r.Context(), c.org, a.Machine, "send", msg)
	s.recordAPI(r, c, a.ID, "send", perr)
	s.settleOnce(once, perr)
	if perr != nil {
		apiFail(w, a.Machine, perr)
		return
	}
	out := map[string]any{"agent": id, "status": "delivered"}
	method, fallback := apiDelivery(raw, msg.Origin.SameOwner)
	if method != "" {
		out["delivery_method"] = method
	}
	if fallback != "" {
		out["fallback_reason"] = fallback
	}
	writeJSON(w, http.StatusAccepted, out)
}

// apiDelivery only forwards known categories, never the daemon's legacy Via label or other data.
// Missing or unfamiliar metadata does not turn an already delivered message into a failed send.
func apiDelivery(raw json.RawMessage, own bool) (method, fallback string) {
	var sent pool.SendResult
	if json.Unmarshal(raw, &sent) != nil || !sent.Delivered {
		return "", ""
	}
	switch sent.DeliveryMethod {
	case agents.DeliveryClaudeTerminal, agents.DeliveryClaudePeerSocket, agents.DeliveryCodexSteer,
		agents.DeliveryCodexQueue, agents.DeliveryPiSocket, agents.DeliveryPiTerminal,
		agents.DeliveryOpenCodeAPI, agents.DeliveryAntigravityTerminal, agents.DeliveryT3Prompt:
		method = sent.DeliveryMethod
	}
	if !own {
		return method, ""
	}
	switch method {
	case agents.DeliveryClaudePeerSocket:
		switch sent.FallbackReason {
		case agents.FallbackClaudeNotIdle, agents.FallbackClaudeTextNotTypable, agents.FallbackClaudeInputUnavailable:
			fallback = sent.FallbackReason
		}
	case agents.DeliveryCodexQueue:
		if sent.FallbackReason == agents.FallbackCodexSteerUnavailable {
			fallback = sent.FallbackReason
		}
	case agents.DeliveryPiTerminal:
		if sent.FallbackReason == agents.FallbackPiExtensionUnavailable {
			fallback = sent.FallbackReason
		}
	}
	return method, fallback
}

func (s *Server) recordAPI(r *http.Request, c apiCaller, target, kind string, perr *pool.Error) {
	s.recordMessage(r, c.org, c.name, target, kind, perr)
}

// claimOnce takes a message's idempotency key before the message is sent. send is whether to send it: not
// when it arrived already (status is 0 then), nor when that cannot be ruled out (status and code say why).
func (s *Server) claimOnce(once, org, text string) (send bool, status int, code, message string) {
	mine, same, delivered, err := s.store.claimSend(once, org, text)
	switch {
	case err != nil:
		s.log.Warn("claiming an Idempotency-Key", "err", err)
		return false, http.StatusServiceUnavailable, "unavailable", "the server could not check this Idempotency-Key just now, so nothing was sent; try again"
	case mine:
		return true, 0, "", ""
	case !same:
		return false, http.StatusConflict, "conflict", "this Idempotency-Key was used for a message that says something else; use a new one for a new message"
	case delivered:
		return false, 0, "", ""
	}
	return false, http.StatusConflict, "unconfirmed", "the first try with this Idempotency-Key is still being delivered, or its machine never answered; look at the agent before sending it again"
}

// settleOnce keeps or frees a claimed key by how its send went; once is empty for a send without one.
func (s *Server) settleOnce(once string, perr *pool.Error) {
	switch {
	case once == "":
	case perr == nil:
		_, _ = s.store.db.Exec(`UPDATE api_sends SET delivered = TRUE WHERE id = ?`, once)
	// One that timed out may have arrived, so its key stays taken: the same message is not sent twice.
	case perr.Code != "timeout":
		_, _ = s.store.db.Exec(`DELETE FROM api_sends WHERE id = ?`, once)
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
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(pool.AskWait + time.Minute))
	raw, perr := s.callFor(r.Context(), pool.AskWait, c.org, a.Machine, "ask",
		pool.LocalAsk{ID: session, Question: in.Question, From: c.name, Origin: s.apiOrigin(c, a.Machine)})
	s.recordAPI(r, c, a.ID, "ask", perr)
	if perr != nil {
		apiFail(w, a.Machine, perr)
		return
	}
	var res pool.AskResult
	if err := json.Unmarshal(raw, &res); err != nil {
		writeError(w, http.StatusBadGateway, "bad_reply", "the machine's answer could not be read")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent": r.PathValue("id"), "answer": res.Answer})
}

// apiStart is what an API call to start an agent says.
type apiStart struct {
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
var apiOpenIn = append(slices.Clone(agents.Multiplexers), "t3", agents.MuxDesktop)

// request is the start as machines take it, or what is wrong with it.
func (in apiStart) request() (pool.StartRequest, string) {
	switch {
	case strings.TrimSpace(in.Prompt) == "" || len(in.Prompt) > maxAPIText || !utf8.ValidString(in.Prompt):
		return pool.StartRequest{}, fmt.Sprintf("prompt is what the agent is to do, at most %d KB", maxAPIText>>10)
	case !pool.ValidMachineName(in.Machine) || pool.IsAgentMachine(in.Machine):
		return pool.StartRequest{}, "machine is the ID of one of your org's machines"
	case !slices.Contains(agents.Kinds, in.Harness):
		return pool.StartRequest{}, "harness is one of " + strings.Join(agents.Kinds, ", ")
	case !path.IsAbs(in.Path):
		return pool.StartRequest{}, "path is a folder on that machine, in full, such as /Users/ada/code/app"
	case in.OpenIn != "" && !slices.Contains(apiOpenIn, in.OpenIn):
		return pool.StartRequest{}, "open_in is one of " + strings.Join(apiOpenIn, ", ")
	case !agents.StartsUnattended(in.Harness, in.OpenIn, in.Prompt):
		return pool.StartRequest{}, "open_in " + in.OpenIn + " starts claude and codex in t3, and codex in desktop"
	case agents.LaunchApp(in.OpenIn) != "" && in.Branch != "":
		return pool.StartRequest{}, "an agent started in an app takes no branch"
	case in.Base != "" && in.Branch == "":
		return pool.StartRequest{}, "base is what a new branch starts from, so it needs a branch"
	}
	req := pool.StartRequest{Machine: in.Machine, Kind: in.Harness, Dir: in.Path, Name: in.Name, Prompt: in.Prompt,
		// Whoever may start agents there chose the folder, and nobody is at the terminal to say so again.
		Trust: true, StartOptions: pool.StartOptions{In: in.OpenIn}}
	if !agents.Named(req.Name) {
		line, _, _ := strings.Cut(strings.TrimSpace(in.Prompt), "\n")
		req.Name = clip(line, 60)
	}
	if in.Branch != "" {
		req.Worktree = &agents.WorktreeSpec{Branch: in.Branch, Base: in.Base}
	}
	return req, ""
}

func (s *Server) handleAPIStart(w http.ResponseWriter, r *http.Request, c apiCaller) {
	var in apiStart
	if !decode(w, r, &in) {
		return
	}
	req, wrong := in.request()
	if wrong != "" {
		writeError(w, http.StatusBadRequest, "bad_request", wrong)
		return
	}
	if member, err := s.store.Member(c.org, in.Machine); err != nil {
		storeError(w, err)
		return
	} else if !member {
		writeError(w, http.StatusNotFound, "not_found", "no machine you can see is named "+in.Machine)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(pool.StartWaitFor(0) + time.Minute))
	raw, perr := s.startOn(r.Context(), c.org, "", "", c.user, s.apiOrigin(c, in.Machine), req)
	s.recordAPI(r, c, in.Machine, "start", perr)
	if perr != nil {
		apiFail(w, in.Machine, perr)
		return
	}
	var res pool.StartResult
	if err := json.Unmarshal(raw, &res); err != nil {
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
func (s *Server) apiStarted(ctx context.Context, c apiCaller, res pool.StartResult, req pool.StartRequest) (apiAgent, error) {
	as := pool.Agent{ID: res.ID, Machine: req.Machine, Kind: req.Kind, Role: pool.RoleMain, Name: req.Name, Cwd: firstOf(res.Worktree, req.Dir)}
	if res.Mux != "" {
		as.Location = &pool.Location{Mux: res.Mux}
	}
	deadline := time.Now().Add(apiAppear)
	for {
		reported, err := s.store.Agents(c.org)
		if err != nil {
			return apiAgent{}, err
		}
		if !slices.ContainsFunc(reported, func(a pool.Agent) bool { return a.ID == res.ID }) && time.Now().Before(deadline) && ctx.Err() == nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		list, ids, err := s.store.APIAgents(c.org, as)
		if err != nil {
			return apiAgent{}, err
		}
		at := slices.IndexFunc(list, func(a pool.Agent) bool { return a.ID == res.ID })
		if at < 0 {
			return apiAgent{}, fmt.Errorf("%s says it started %q, which is no agent's ID", req.Machine, res.ID)
		}
		out := s.apiAgentOf(list[at], ids[res.ID], s.ownerOf(c.org))
		if list[at].Status == "" {
			out.Status = apiStarting
		}
		out.Name = req.Name // what its program calls it at first says less
		return out, nil
	}
}

func (s *Server) handleAPIStop(w http.ResponseWriter, r *http.Request, c apiCaller) {
	a, session, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	if pool.IsAgentMachine(a.Machine) {
		writeError(w, http.StatusConflict, "hire", "a hire is not stopped through the API; remove it in the console, under Hires")
		return
	}
	force := r.URL.Query().Get("force") == "true"
	wait := pool.StopWaitFor(nil)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + time.Minute))
	raw, perr := s.callFor(r.Context(), wait, c.org, a.Machine, pool.StopCall(true),
		pool.LocalStop{ID: session, RemoveWorktree: true, Force: force, Origin: s.apiOrigin(c, a.Machine)})
	s.recordAPI(r, c, a.ID, "stop", perr)
	if perr != nil {
		apiFail(w, a.Machine, perr)
		return
	}
	var res pool.StopResult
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
