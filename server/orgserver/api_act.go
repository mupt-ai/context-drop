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

	"contextdrop.dev/context-drop/core/pool"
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
	res, err := s.db.Exec(`INSERT INTO sent_once (id, org, text_hash, at) VALUES (?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		id, org, hash(text), time.Now().UnixMilli())
	if err != nil {
		return false, was, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err == nil, was, err
	}
	var said string
	err = s.db.QueryRow(`SELECT text_hash, delivered, message FROM sent_once WHERE id = ?`, id).Scan(&said, &was.delivered, &was.message)
	was.same = said == hash(text)
	return false, was, err
}

// apiStarting is the status of an agent that was just started and has not reported one yet.
const apiStarting = "starting"

// apiFail answers a call a machine refused or could not take.
func apiFail(w http.ResponseWriter, machine string, perr *pool.Error) {
	switch perr.Code {
	case "forbidden":
		writeError(w, http.StatusForbidden, "not_allowed", perr.Message)
	case "offline":
		writeError(w, http.StatusServiceUnavailable, "machine_offline", machine+" is asleep or disconnected")
	case pool.CodeNotAsking:
		writeError(w, http.StatusConflict, pool.CodeNotAsking, perr.Message)
	case "busy":
		writeError(w, http.StatusConflict, "busy", "the agent is in the middle of something; add ?force=true to stop it anyway")
	case pool.CodeUncommitted:
		writeError(w, http.StatusConflict, "uncommitted", "the agent has work it has not committed; add ?force=true to stop it and throw that work away")
	default:
		fail(w, perr)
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
	o := &pool.Origin{Person: c.name, Owner: c.user, SameOwner: s.store.Owns(c.org, c.user, machine), Human: true}
	if pool.IsAgentMachine(machine) {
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
			origin: func(string) *pool.Origin { return &pool.Origin{APIKey: c.key} }}, nil
	}
	a, err := s.personAuthor(r, c.org, c.user)
	a.origin = func(machine string) *pool.Origin {
		o := s.apiOrigin(c, machine)
		if c.may(canStart) {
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
	a, _, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	id := r.PathValue("id")
	from, err := s.keyAuthor(r, c)
	if err != nil {
		storeError(w, err)
		return
	}
	sent, perr := s.sendTo(r.Context(), from, id, Message{Text: in.Text}, c.once(r))
	switch {
	case perr != nil:
		apiFail(w, a.Machine, perr)
		return
	case sent.Duplicate:
		writeJSON(w, http.StatusOK, map[string]any{"agent": id, "status": "delivered", "duplicate": true})
		return
	}
	out := map[string]any{"agent": id, "status": "delivered"}
	if res := sent.Results[0]; res.DeliveryMethod != "" {
		out["delivery_method"] = res.DeliveryMethod
		if res.FallbackReason != "" {
			out["fallback_reason"] = res.FallbackReason
		}
	}
	writeJSON(w, http.StatusAccepted, out)
}

// knownDelivery is how a message was delivered as the API documents it, never anything else a daemon says, and why
// it was not the first way only for an agent of the sender's own.
// Missing or unfamiliar metadata does not turn an already delivered message into a failed send.
func knownDelivery(sent pool.SendResult, own bool) (method, fallback string) {
	if !sent.Delivered {
		return "", ""
	}
	switch sent.DeliveryMethod {
	case pool.DeliveryClaudeTerminal, pool.DeliveryClaudePeerSocket, pool.DeliveryCodexSteer,
		pool.DeliveryCodexQueue, pool.DeliveryPiSocket, pool.DeliveryPiTerminal,
		pool.DeliveryOpenCodeAPI, pool.DeliveryAntigravityTerminal, pool.DeliveryT3Prompt:
		method = sent.DeliveryMethod
	}
	if !own {
		return method, ""
	}
	switch method {
	case pool.DeliveryClaudePeerSocket:
		switch sent.FallbackReason {
		case pool.FallbackClaudeNotIdle, pool.FallbackClaudeTextNotTypable, pool.FallbackClaudeInputUnavailable:
			fallback = sent.FallbackReason
		}
	case pool.DeliveryCodexQueue:
		if sent.FallbackReason == pool.FallbackCodexSteerUnavailable {
			fallback = sent.FallbackReason
		}
	case pool.DeliveryPiTerminal:
		if sent.FallbackReason == pool.FallbackPiExtensionUnavailable {
			fallback = sent.FallbackReason
		}
	}
	return method, fallback
}

func (s *Server) recordAPI(r *http.Request, c apiCaller, target, kind string, perr *pool.Error) {
	s.recordMessage(r, c.org, c.name, target, kind, perr)
}

// claimOnce takes a message's idempotency key before the message is sent. send is whether to send it: not
// when it arrived already, as message, and it fails when that cannot be ruled out.
func (s *Server) claimOnce(once, org, text string) (send bool, message string, perr *pool.Error) {
	mine, was, err := s.store.claimSend(once, org, text)
	switch {
	case err != nil:
		s.log.Warn("claiming an Idempotency-Key", "err", err)
		return false, "", pool.Errorf("unavailable", "the server could not check this Idempotency-Key just now, so nothing was sent; try again")
	case mine:
		return true, "", nil
	case !was.same:
		return false, "", pool.Errorf("conflict", "this Idempotency-Key was used for a message that says something else; use a new one for a new message")
	case was.delivered:
		return false, was.message, nil
	}
	return false, "", pool.Errorf("unconfirmed", "the first try with this Idempotency-Key is still being delivered, or its machine never answered; look at the agent before sending it again")
}

// settleOnce keeps or frees a claimed key by how its send went; once is empty for a send without one.
func (s *Server) settleOnce(once string, sent []pool.SendResult, perr *pool.Error) {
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
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(pool.AskWait + time.Minute))
	describe := s.members(c.org)
	answer, perr := s.ask(r.Context(), c.org, a.Machine, Message{From: describe(c.user), To: describe(a.ID), Text: in.Question, Human: true},
		pool.LocalAsk{ID: session, Question: in.Question, From: c.name, Origin: s.apiOrigin(c, a.Machine)})
	s.recordAPI(r, c, a.ID, "ask", perr)
	if perr != nil {
		apiFail(w, a.Machine, perr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent": r.PathValue("id"), "answer": answer})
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
var apiOpenIn = append(slices.Clone(pool.Multiplexers), "t3", pool.MuxDesktop)

// request is the start as machines take it, or what is wrong with it.
func (in apiStart) request() (pool.StartRequest, string) {
	switch {
	case strings.TrimSpace(in.Prompt) == "" || len(in.Prompt) > maxAPIText || !utf8.ValidString(in.Prompt):
		return pool.StartRequest{}, fmt.Sprintf("prompt is what the agent is to do, at most %d KB", maxAPIText>>10)
	case !pool.ValidMachineName(in.Machine) || pool.IsAgentMachine(in.Machine):
		return pool.StartRequest{}, "machine is the ID of one of your org's machines"
	case !slices.Contains(pool.Kinds, in.Harness):
		return pool.StartRequest{}, "harness is one of " + strings.Join(pool.Kinds, ", ")
	case !path.IsAbs(in.Path):
		return pool.StartRequest{}, "path is a folder on that machine, in full, such as /Users/ada/code/app"
	case in.OpenIn != "" && !slices.Contains(apiOpenIn, in.OpenIn):
		return pool.StartRequest{}, "open_in is one of " + strings.Join(apiOpenIn, ", ")
	case !pool.StartsUnattended(in.Harness, in.OpenIn, in.Prompt):
		return pool.StartRequest{}, "open_in " + in.OpenIn + " starts claude and codex in t3, and codex in desktop"
	case pool.LaunchApp(in.OpenIn) != "" && in.Branch != "":
		return pool.StartRequest{}, "an agent started in an app takes no branch"
	case in.Base != "" && in.Branch == "":
		return pool.StartRequest{}, "base is what a new branch starts from, so it needs a branch"
	}
	req := pool.StartRequest{Machine: in.Machine, Kind: in.Harness, Dir: in.Path, Name: in.Name, Prompt: in.Prompt,
		// Whoever may start agents there chose the folder, and nobody is at the terminal to say so again.
		Trust: true, StartOptions: pool.StartOptions{In: in.OpenIn}}
	if !pool.HasName(req.Name) {
		line, _, _ := strings.Cut(strings.TrimSpace(in.Prompt), "\n")
		req.Name = clip(line, 60)
	}
	if in.Branch != "" {
		req.Worktree = &pool.WorktreeSpec{Branch: in.Branch, Base: in.Base}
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
	raw, perr := s.startOn(r.Context(), c.org, "", "", c.user, s.apiOrigin(c, in.Machine), req, nil)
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
	as := pool.Agent{ID: res.ID, Machine: req.Machine, Kind: req.Kind, Role: pool.RoleMain, Name: req.Name, Cwd: cmp.Or(res.Worktree, req.Dir)}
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
	raw, perr := s.callFor(r.Context(), wait, c.org, a.Machine, pool.CallStop,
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
