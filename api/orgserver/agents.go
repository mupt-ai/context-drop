package orgserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// agents returns every agent in the org, from every server; a disconnected machine's agents are offline.
func (s *Server) agents(org string) []pool.Agent {
	list, err := s.store.Agents(org)
	if err != nil {
		s.log.Warn("presence", "err", err)
	}
	return byLastActive(list)
}

// byLastActive orders agents most recently active first, each main agent
// followed by the agents running inside it.
func byLastActive(list []pool.Agent) []pool.Agent {
	present := map[string]bool{}
	for _, a := range list {
		present[a.ID] = true
	}
	var roots []pool.Agent
	children := map[string][]pool.Agent{}
	for _, a := range list {
		if a.Root != "" && present[a.Root] {
			children[a.Root] = append(children[a.Root], a)
		} else {
			roots = append(roots, a)
		}
	}
	latest := func(a pool.Agent) string {
		t := a.LastActive
		for _, c := range children[a.ID] {
			t = max(t, c.LastActive)
		}
		return t
	}
	newest := func(xs []pool.Agent, at func(pool.Agent) string) {
		sort.SliceStable(xs, func(i, j int) bool {
			if at(xs[i]) != at(xs[j]) {
				return at(xs[i]) > at(xs[j])
			}
			return xs[i].ID < xs[j].ID
		})
	}
	newest(roots, latest)
	out := make([]pool.Agent, 0, len(list))
	for _, r := range roots {
		out = append(out, r)
		kids := children[r.ID]
		newest(kids, func(a pool.Agent) string { return a.LastActive })
		out = append(out, kids...)
	}
	return out
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request, c caller) {
	if !allowed(w, c, "list") {
		return
	}
	var sel pool.Selector
	if !decode(w, r, &sel) {
		return
	}
	// Each agent says whose it is; a CLI from before people reads the agent alone.
	out := []pool.Listed{}
	owner := s.ownerOf(c.org)
	for _, a := range s.agents(c.org) {
		if sel.Matches(a) {
			out = append(out, pool.Listed{Agent: a, Owner: owner(a)})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleListView answers `cdrop list`: the agents its view keeps, so a large org sends only those. The
// sessions the asking machine found on itself count only for that machine.
func (s *Server) handleListView(w http.ResponseWriter, r *http.Request, c caller) {
	if !allowed(w, c, "list") {
		return
	}
	var q pool.ListQuery
	// A machine with many sessions sends them all, so this takes more than other calls.
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&q); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return
	}
	if q.StartedBy == "me" {
		writeError(w, http.StatusBadRequest, "bad_request", "started_by requires an explicit starter ID or name")
		return
	}
	snapshot := s.agents(c.org)
	f, err := s.listFleet(c.org, snapshot, func(string) bool { return true }, "", q.StartedBy)
	if err != nil {
		storeError(w, err)
		return
	}
	rows := pool.WithHere(pool.Listing(snapshot), q.Selector, c.machine, q.Here)
	owner := s.ownerOf(c.org)
	kept := rows[:0]
	for _, row := range rows {
		if f.members != nil && !f.members[row.ID] {
			continue
		}
		row.StartedBy, row.Owner = f.direct[row.ID], owner(row.Agent)
		kept = append(kept, row)
	}
	page := q.Page(kept)
	page.StartedBy = q.StartedBy
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleRead(w http.ResponseWriter, r *http.Request, c caller) {
	if !allowed(w, c, "read") {
		return
	}
	var in struct {
		ID string `json:"id"`
		pool.ReadOptions
	}
	if !decode(w, r, &in) {
		return
	}
	_, machine, session, err := s.resolveAgent(c.org, in.ID)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	// A mod reads as nobody in particular, which a personal hire refuses.
	origin := &pool.Origin{}
	if c.mod == nil {
		origin = &pool.Origin{Machine: c.machine, Sender: c.machineSource(), Owner: s.store.Owner(c.org, c.machine)}
	}
	out, perr := s.call(r.Context(), c.org, machine, "read", pool.LocalRead{ID: session, ReadOptions: in.ReadOptions, Origin: origin})
	if perr != nil {
		writeError(w, statusFor(perr), perr.Code, perr.Message)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}

// handleAsk has a copy of one agent answer a question, on the machine that runs it. It reads the
// agent's context and changes nothing, so it needs the same capability as read.
func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request, c caller) {
	if !allowed(w, c, "read") {
		return
	}
	var in pool.AskRequest
	if !decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Question) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "question is empty")
		return
	}
	id, machine, session, err := s.resolveAgent(c.org, in.ID)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	in.ID = id
	from := sender(in.From, c.machine)
	if c.mod != nil {
		from, in.Agent = "mod "+c.mod.Mod, ""
	}
	replyTo := ""
	if in.Agent != "" {
		if _, _, ok := pool.SplitID(c.machine + "/" + in.Agent); ok {
			replyTo = c.machine + "/" + in.Agent
		}
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(pool.AskWait + time.Minute))
	origin := &pool.Origin{}
	if c.mod == nil {
		origin = &pool.Origin{Machine: c.machine, SameOwner: s.store.SameOwner(c.org, c.machine, machine)}
	}
	// An agent's question shows in the console while it is being answered, then with its answer.
	kept := ""
	if replyTo != "" && c.mod == nil && s.keepsChat() {
		describe := s.chatAgents(c.org)
		kept = s.keepMessage(c.org, ChatMessage{Kind: chatAsk, From: describe(replyTo), To: describe(in.ID), Text: in.Question})
	}
	out, perr := s.callFor(r.Context(), pool.AskWait, c.org, machine, "ask", pool.LocalAsk{ID: session, Question: in.Question, From: from, ReplyTo: replyTo, Origin: origin})
	s.recordMessage(r, c.org, c.actor(replyTo), in.ID, "ask", perr)
	if perr != nil {
		s.answerMessage(c.org, kept, "", perr)
		writeError(w, statusFor(perr), perr.Code, perr.Message)
		return
	}
	var res pool.AskResult
	_ = json.Unmarshal(out, &res)
	s.answerMessage(c.org, kept, res.Answer, nil)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}

// handleStart starts an agent on another machine. Only machines may: the target decides whether it lets
// the org start agents at all, and whose machines it takes them from, as it does for messages.
func (s *Server) handleStart(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in pool.StartRequest
	if !decode(w, r, &in) {
		return
	}
	if !pool.ValidMachineName(in.Machine) {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("%q is not a machine name", in.Machine))
		return
	}
	if strings.TrimSpace(in.Kind) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "name the agent to start, such as claude or codex")
		return
	}
	replyTo := ""
	if in.Agent != "" {
		if _, _, ok := pool.SplitID(c.machine + "/" + in.Agent); ok {
			replyTo = c.machine + "/" + in.Agent
		}
	}
	if t := in.AppearWithin(); t < 0 || t > pool.MaxStartTimeout {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("the time for an agent to appear must be between 0 and %s", pool.MaxStartTimeout))
		return
	}
	wait := pool.StartWaitFor(in.AppearWithin())
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + time.Minute))
	// The machine decides who may start agents on it: by its owner, by machine, or by person.
	origin := &pool.Origin{Machine: c.machine, SameOwner: s.store.SameOwner(c.org, c.machine, in.Machine), Owner: s.store.Owner(c.org, c.machine)}
	in.From = sender(in.From, c.machine)
	out, perr := s.startOn(r.Context(), c.org, c.machine, replyTo, "", origin, in)
	s.recordMessage(r, c.org, c.actor(replyTo), in.Machine, "start", perr)
	if perr != nil {
		writeError(w, statusFor(perr), perr.Code, perr.Message)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}

// startOn asks in.Machine to start an agent for asker, a machine, and its session replyTo if an agent
// asks, and returns the machine's answer. origin is who the machine is told asks; in.From is the name
// the prompt arrives under. It records who started the agent, for the starts that agent asks for in turn:
// requester when the server knows whose request it is (a hire's turn), else the person behind
// the asking agent.
func (s *Server) startOn(ctx context.Context, org, asker, replyTo, requester string, origin *pool.Origin, in pool.StartRequest) (json.RawMessage, *pool.Error) {
	return s.startOnWithScope(ctx, org, asker, replyTo, requester, origin, in, nil)
}

func (s *Server) startOnWithScope(ctx context.Context, org, asker, replyTo, requester string, origin *pool.Origin, in pool.StartRequest, scope *pool.AuthorizedHireStart) (json.RawMessage, *pool.Error) {
	// Options go in their own call, which a machine too old to use them refuses instead of ignoring.
	method := pool.StartCall(asker, in.StartOptions)
	var repos []string
	if in.Worktree != nil && pool.IsAgentMachine(asker) {
		for _, ext := range s.Extensions {
			if p, ok := ext.(interface {
				AgentRepos(string, string) ([]string, error)
			}); ok {
				scope, err := p.AgentRepos(org, asker)
				if err != nil {
					return nil, pool.Errorf("forbidden", "the hire repository scope is unavailable")
				}
				if len(scope) > 0 && !slices.Contains(scope, "*") {
					method = pool.CallStartWorktreeScoped
					repos = scope
				}
				break
			}
		}
	}
	if scope != nil {
		method = pool.CallHireStart
	}
	began := time.Now()
	out, perr := s.callFor(ctx, pool.StartWaitFor(in.AppearWithin()), org, in.Machine, method, pool.LocalStart{
		Kind: in.Kind, Dir: in.Dir, Name: in.Name, Prompt: in.Prompt, Trust: in.Trust,
		From: in.From, ReplyTo: replyTo, Origin: origin, AllowedRepos: repos, HireScope: scope, StartOptions: in.StartOptions,
	})
	s.explainUnowned(org, in.Machine, perr)
	if perr != nil {
		// The agent may have been opened all the same, to show up later.
		if perr.Pane != "" {
			s.noteStarter(org, asker, replyTo, requester, in.Machine, began, pool.StartResult{Mux: perr.Mux, Pane: perr.Pane})
		}
		return nil, perr
	}
	var res pool.StartResult
	if json.Unmarshal(out, &res) == nil {
		s.noteStarter(org, asker, replyTo, requester, in.Machine, began, res)
	}
	return out, nil
}

// explainUnowned adds to a refused start or stop how to fix the usual reason for it on a server where
// people sign in: the machine lets its owner's machines in (--allow-start mine), but nobody has added it,
// so no machine counts as its owner's. Signing in from `cdrop web` on it makes it the person's.
func (s *Server) explainUnowned(org, machine string, perr *pool.Error) {
	if perr == nil || perr.Code != "forbidden" || len(s.Logins) == 0 || s.Tailnet || s.store.Owner(org, machine) != "" {
		return
	}
	list, err := s.store.Machines(org)
	if err != nil {
		return
	}
	for _, m := range list {
		if m.Name == machine && slices.Contains(m.AllowStart, pool.StartMine) {
			perr.Message += fmt.Sprintf("; it lets its owner's machines in, but nobody has added %s as theirs: run `cdrop web` on it and sign in to make it yours", machine)
			return
		}
	}
}

// handleStop stops agents on another machine: one by its ID, or the top-level agents of one machine. Only
// machines may, and each target machine takes it from whoever it lets start agents there.
func (s *Server) handleStop(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in pool.StopRequest
	if !decode(w, r, &in) {
		return
	}
	if in.Timeout != nil && (*in.Timeout < 0 || *in.Timeout > pool.MaxStopTimeout) {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("the time for an agent to end must be between 0 and %s", pool.MaxStopTimeout))
		return
	}
	replyTo := ""
	if in.Agent != "" {
		if _, _, ok := pool.SplitID(c.machine + "/" + in.Agent); ok {
			replyTo = c.machine + "/" + in.Agent
		}
	}
	var targets []string
	switch {
	case in.Target.ID != "":
		if _, _, err := splitAgent(in.Target.ID); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		targets = []string{in.Target.ID}
	case !pool.ValidMachineName(in.Target.Machine):
		writeError(w, http.StatusBadRequest, "bad_request", "name an agent ID, or the machine whose agents to stop")
		return
	default:
		// Main agents only: a subagent ends with the session it runs in. Never the agent that asks.
		for _, a := range s.agents(c.org) {
			if a.Role == pool.RoleMain && a.Status != pool.StatusOffline && a.ID != replyTo && in.Target.Matches(a) {
				targets = append(targets, a.ID)
			}
		}
		if len(targets) == 0 {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no connected agent on %s matches", in.Target.Machine))
			return
		}
	}
	wait := pool.StopWaitFor(in.Timeout)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + time.Minute))
	results := make([]pool.StopResult, len(targets))
	var wg sync.WaitGroup
	for i, id := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			full, machine, session, err := s.resolveAgent(c.org, id)
			if err != nil {
				results[i] = pool.StopResult{ID: id, Error: pool.AsError(err)}
				return
			}
			id := full
			// The machine decides, by the list of who may start agents on it.
			origin := &pool.Origin{Machine: c.machine, SameOwner: s.store.SameOwner(c.org, c.machine, machine), Owner: s.store.Owner(c.org, c.machine)}
			raw, perr := s.callFor(r.Context(), wait, c.org, machine, pool.StopCall(in.RemoveWorktree), pool.LocalStop{ID: session, RemoveWorktree: in.RemoveWorktree, Force: in.Force, Timeout: in.Timeout, Origin: origin})
			s.recordMessage(r, c.org, c.actor(replyTo), id, "stop", perr)
			s.explainUnowned(c.org, machine, perr)
			var res pool.StopResult
			if perr == nil {
				_ = json.Unmarshal(raw, &res)
			}
			res.ID, res.Error = id, perr
			results[i] = res
		}()
	}
	wg.Wait()
	if in.Target.ID == "" {
		// The list of a machine's agents is as old as its last report: one that ended since was not asked for.
		results = slices.DeleteFunc(results, func(r pool.StopResult) bool { return r.Error != nil && r.Error.Code == "not_found" })
		if len(results) == 0 {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no connected agent on %s matches", in.Target.Machine))
			return
		}
	}
	writeJSON(w, http.StatusOK, pool.StopResponse{Results: results})
}

// agentName is what people see an agent called: its session's name, or else its harness and session ID.
func (s *Server) agentName(org, id string) string {
	_, session, _ := pool.SplitID(id)
	list, err := s.store.Agents(org)
	if err != nil {
		s.log.Warn("presence", "err", err)
	}
	for _, a := range list {
		if a.ID != id {
			continue
		}
		if name := strings.Join(strings.Fields(a.Name), " "); name != "" {
			if r := []rune(name); len(r) > 64 {
				name = string(r[:64])
			}
			return name
		}
		if a.Kind != "" {
			return a.Kind + " " + session
		}
	}
	return session
}

// sender is the name a message is delivered under. The machine comes from the
// caller's credential, so no machine can speak as another; a name the caller
// gives is only a label in front of it.
func sender(label, machine string) string {
	label = strings.Join(strings.Fields(label), " ")
	if label == "" || label == machine {
		return machine
	}
	if r := []rune(label); len(r) > 64 {
		label = string(r[:64])
	}
	return label + "@" + machine
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request, c caller) {
	var in pool.SendRequest
	if !decode(w, r, &in) {
		return
	}
	// Posting to people needs only the extension's capability; messaging agents needs send.
	to := in.PeopleTarget()
	addressed := to // what the sender named: a person, or a place an extension knows
	var ext extensionapi.Binding
	if to != "" && in.IdempotencyKey != "" {
		writeError(w, http.StatusBadRequest, "bad_request", "an idempotency key is for a message to one agent")
		return
	}
	if to != "" {
		if !pool.IsPeopleTarget(to) {
			// Anything but an extension's own target names a person by their ID, who is reached over the first
			// of the ways the org's extensions reach them. Looking an ID up says who is in the org, so a mod
			// needs list for it, as it does to list people.
			if !allowed(w, c, "list") {
				return
			}
			target, perr := s.personTarget(r.Context(), c.org, c.machine, to)
			if perr != nil {
				writeError(w, statusFor(perr), perr.Code, perr.Message)
				return
			}
			to = target
		}
		s.syncOrgExtensions(c.org)
		var ok bool
		if ext, ok = s.registry().Owns(c.org, to); !ok {
			writeError(w, http.StatusBadRequest, "unsupported", fmt.Sprintf("no extension on this server sends to %q", to))
			return
		}
		if !allowed(w, c, ext.Manifest().Name) {
			return
		}
	} else if !allowed(w, c, "send") {
		return
	}
	if c.mod != nil { // a mod speaks as itself, and no agent replies to it
		in.Agent = ""
	}
	if strings.TrimSpace(in.Text) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "message is empty")
		return
	}
	from := sender(in.From, c.machine)
	if c.mod != nil {
		from = "mod " + c.mod.Mod
	}
	replyTo := ""
	if in.Agent != "" {
		if _, _, ok := pool.SplitID(c.machine + "/" + in.Agent); ok {
			replyTo = c.machine + "/" + in.Agent
		}
	}
	if ext != nil {
		if replyTo != "" {
			from = s.agentName(c.org, replyTo)
		}
		if !in.Target.IsZero() {
			writeError(w, http.StatusBadRequest, "bad_request", "send to agents or to people, not both at once")
			return
		}
		res, perr := ext.Send(r.Context(), c.ext(), to, in.Text, from, replyTo)
		s.recordMessage(r, c.org, c.actor(replyTo), addressed, "send", perr)
		if perr != nil {
			writeError(w, statusFor(perr), perr.Code, perr.Message)
			return
		}
		s.trackSent(r.Context(), sentMessage{org: c.org, from: c.sentBy(replyTo), to: partyHuman, via: s.via(ext.Manifest().Name), reached: 1})
		if addressed != to {
			res.ID = addressed
			res.Via = firstOf(res.Via, ext.Manifest().Name)
		}
		writeJSON(w, http.StatusOK, pool.SendResponse{Results: []pool.SendResult{res}})
		return
	}
	if in.Target.IsZero() {
		writeError(w, http.StatusBadRequest, "bad_request", "name a target: an agent ID, or all, machine, cwd, or kind")
		return
	}
	var targets []string
	once := ""
	if in.IdempotencyKey != "" {
		if c.mod != nil || in.Target.ID == "" {
			writeError(w, http.StatusBadRequest, "bad_request", "an idempotency key is for a message to one agent")
			return
		}
		// The key is of the agent, however it was named.
		full, _, _, err := s.resolveAgent(c.org, in.Target.ID)
		if err != nil {
			writeAgentError(w, err)
			return
		}
		once = hash("machine\x00" + c.org + "\x00" + c.machine + "\x00" + full + "\x00" + in.IdempotencyKey)
		switch send, status, code, message := s.claimOnce(once, c.org, in.Text); {
		case send:
		case status == 0:
			writeJSON(w, http.StatusOK, pool.SendResponse{Results: []pool.SendResult{{ID: full, Delivered: true}}, Idempotent: true, Duplicate: true})
			return
		default:
			writeError(w, status, code, message)
			return
		}
	}
	if in.Target.ID != "" {
		if _, _, err := splitAgent(in.Target.ID); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		targets = []string{in.Target.ID}
	} else {
		// A group goes to main agents only; their subagents hear it through them.
		for _, a := range s.agents(c.org) {
			// The sending agent is left out of its own group.
			if a.Role == pool.RoleMain && a.Status != pool.StatusOffline && a.ID != replyTo && in.Target.Matches(a) {
				targets = append(targets, a.ID)
			}
		}
		if len(targets) == 0 {
			writeError(w, http.StatusNotFound, "not_found", "no connected agent matches")
			return
		}
	}
	keeps := replyTo != "" && c.mod == nil && s.keepsChat()
	var before func(id string) ChatAgent
	if keeps {
		before = s.chatAgents(c.org) // a subagent may end while its message is delivered
	}
	results := make([]pool.SendResult, len(targets))
	var wg sync.WaitGroup
	for i, id := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			full, machine, session, err := s.resolveAgent(c.org, id)
			if err != nil {
				results[i] = pool.SendResult{ID: id, Error: pool.AsError(err)}
				return
			}
			id := full
			origin := &pool.Origin{}
			if c.mod == nil {
				origin = &pool.Origin{Machine: c.machine, SameOwner: s.store.SameOwner(c.org, c.machine, machine)}
				if pool.IsAgentMachine(machine) {
					// A hire binds the person behind the sending agent to the turn the message starts.
					origin.Requester, _ = s.starterOf(c.org, c.machine, replyTo)
					origin.Sender = c.machineSource()
				}
			}
			raw, perr := s.call(r.Context(), c.org, machine, "send", pool.LocalSend{ID: session, Text: in.Text, From: from, ReplyTo: replyTo, Origin: origin})
			s.recordMessage(r, c.org, c.actor(replyTo), id, "send", perr)
			res := pool.SendResult{ID: id, Error: perr}
			if perr == nil {
				if err := json.Unmarshal(raw, &res); err != nil {
					res = pool.SendResult{ID: id, Error: pool.AsError(err)}
				}
			}
			results[i] = res
		}()
	}
	wg.Wait()
	reached := 0
	for _, res := range results {
		if res.Error == nil {
			reached++
		}
	}
	s.trackSent(r.Context(), sentMessage{org: c.org, from: c.sentBy(replyTo), to: partyAgent, via: viaCdrop, reached: reached})
	// What one agent said to others is kept for the console; a group send is kept once for each of them.
	if keeps {
		after := s.chatAgents(c.org)
		describe := func(id string) ChatAgent {
			a := after(id)
			a.main = cmp.Or(a.main, before(id).main)
			return a
		}
		batch := ""
		if len(targets) > 1 {
			batch = newID()
		}
		for i, id := range targets {
			m := ChatMessage{Kind: chatSend, From: describe(replyTo), To: describe(id), Text: in.Text, Via: results[i].Via, Error: results[i].Error}
			if batch != "" {
				m.Batch, m.BatchSize = batch, len(targets)
			}
			s.keepSent(c.org, m, results[i])
		}
	}
	if once != "" {
		s.settleOnce(once, results[0].Error)
	}
	if len(results) == 1 && results[0].Error != nil && in.Target.ID != "" {
		writeError(w, statusFor(results[0].Error), results[0].Error.Code, results[0].Error.Message)
		return
	}
	writeJSON(w, http.StatusOK, pool.SendResponse{Results: results, Idempotent: once != ""})
}
