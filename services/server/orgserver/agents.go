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

	"contextdrop.dev/context-drop/core/agentapi"
)

// What a machine or a mod does with the org's agents: list, read, ask, start, stop and message them.

// agents returns every agent in the org, from every server; a disconnected machine's agents are offline.
func (s *Server) agents(org string) []agentapi.Agent {
	list, err := s.store.Agents(org)
	if err != nil {
		s.log.Warn("presence", "err", err)
	}
	return byLastActive(list)
}

// byLastActive orders agents most recently active first, each main agent
// followed by the agents running inside it.
func byLastActive(list []agentapi.Agent) []agentapi.Agent {
	present := map[string]bool{}
	for _, a := range list {
		present[a.ID] = true
	}
	var roots []agentapi.Agent
	children := map[string][]agentapi.Agent{}
	for _, a := range list {
		if a.Root != "" && present[a.Root] {
			children[a.Root] = append(children[a.Root], a)
		} else {
			roots = append(roots, a)
		}
	}
	latest := func(a agentapi.Agent) string {
		t := a.LastActive
		for _, c := range children[a.ID] {
			t = max(t, c.LastActive)
		}
		return t
	}
	newest := func(xs []agentapi.Agent, at func(agentapi.Agent) string) {
		sort.SliceStable(xs, func(i, j int) bool {
			if at(xs[i]) != at(xs[j]) {
				return at(xs[i]) > at(xs[j])
			}
			return xs[i].ID < xs[j].ID
		})
	}
	newest(roots, latest)
	out := make([]agentapi.Agent, 0, len(list))
	for _, r := range roots {
		out = append(out, r)
		kids := children[r.ID]
		newest(kids, func(a agentapi.Agent) string { return a.LastActive })
		out = append(out, kids...)
	}
	return out
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request, c caller) {
	if !allowed(w, c, "list") {
		return
	}
	var sel agentapi.Selector
	if !decode(w, r, &sel) {
		return
	}
	out := []agentapi.Listed{}
	owner := s.ownerOf(c.org)
	for _, a := range s.agents(c.org) {
		if sel.Matches(a) {
			out = append(out, agentapi.Listed{Agent: a, Owner: owner(a)})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleListView answers `cdrop list`: the members its view keeps, so a large org sends only those. The
// sessions the asking machine found on itself count only for that machine. A selector's ID is the name of one member.
func (s *Server) handleListView(w http.ResponseWriter, r *http.Request, c caller) {
	if !allowed(w, c, "list") {
		return
	}
	var q agentapi.ListQuery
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
	asker := s.store.Owner(c.org, c.machine)
	kept, err := s.peopleAndGroups(c.org, asker)
	if err != nil {
		storeError(w, err)
		return
	}
	if q.Owner != "" {
		ids, perr := s.resolve(c.org, asker, q.Owner)
		if perr != nil || len(ids) != 1 || !agentapi.IsPersonID(ids[0]) {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("nobody in %s is called %q", c.org, q.Owner))
			return
		}
		q.Owner = ids[0]
	}
	one, err := s.store.typed(c.org, strings.ToLower(q.Selector.ID))
	if err != nil {
		storeError(w, err)
		return
	}
	sel := q.Selector
	sel.ID = ""
	kept = slices.DeleteFunc(kept, func(m agentapi.Listed) bool {
		return f.members != nil || len(q.Statuses) > 0 || !sel.Matches(m.Agent)
	})
	owner := s.ownerOf(c.org)
	for _, row := range agentapi.WithHere(agentapi.Listing(snapshot), sel, c.machine, q.Here) {
		if f.members == nil || f.members[row.ID] {
			row.StartedBy, row.Owner = f.direct[row.ID], owner(row.Agent)
			kept = append(kept, row)
		}
	}
	if one != "" {
		q.View.All = true
		kept = slices.DeleteFunc(kept, func(m agentapi.Listed) bool { return m.TypedAs() != one && m.ID != one && !(one == "me" && m.You) })
	}
	writeJSON(w, http.StatusOK, q.Page(kept))
}

// handleLinks tells a machine where its person changes how they are notified, which only they do, signed in.
func (s *Server) handleLinks(w http.ResponseWriter, r *http.Request, c caller) {
	switch {
	case !machinesOnly(w, c):
	case !s.accounts():
		writeError(w, http.StatusBadRequest, "unsupported", "nobody signs in to this server, so there is nobody to notify")
	default:
		writeJSON(w, http.StatusOK, map[string]string{"open": s.linksPage(r, c.org)})
	}
}

func (s *Server) handleRead(w http.ResponseWriter, r *http.Request, c caller) {
	if !allowed(w, c, "read") {
		return
	}
	var in struct {
		ID string `json:"id"`
		agentapi.ReadOptions
	}
	if !decode(w, r, &in) {
		return
	}
	_, machine, session, err := s.resolveAgent(c.org, in.ID)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	// A mod reads as nobody in particular.
	origin := &agentapi.Origin{}
	if c.mod == nil {
		origin = &agentapi.Origin{Machine: c.machine, Sender: c.machineSource(), Owner: s.store.Owner(c.org, c.machine)}
	}
	out, perr := s.call(r.Context(), c.org, machine, "read", agentapi.LocalRead{ID: session, ReadOptions: in.ReadOptions, Origin: origin})
	if perr != nil {
		fail(w, perr)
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
	var in agentapi.AskRequest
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
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(agentapi.AskWait + time.Minute))
	a := s.author(r, c, in.From, in.Agent)
	answer, perr := s.ask(r.Context(), c.org, machine, Message{From: a.Member, To: s.members(c.org)(id), Text: in.Question},
		agentapi.LocalAsk{ID: session, Question: in.Question, From: a.from, ReplyTo: a.replyTo, Origin: a.origin(machine)})
	s.recordMessage(r, c.org, a.logged(), id, "ask", perr)
	if perr != nil {
		fail(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, agentapi.AskResult{ID: id, Answer: answer})
}

// ask has a copy of an agent answer a question. m is the question as it is kept, which shows in the console while
// it is being answered, then with its answer.
func (s *Server) ask(ctx context.Context, org, machine string, m Message, in agentapi.LocalAsk) (answer string, perr *agentapi.Error) {
	m.Kind = kindAsk
	kept, err := s.keepMessage(org, m)
	if err != nil {
		s.log.Warn("keeping a question", "org", org, "err", err)
	}
	raw, perr := s.callFor(ctx, agentapi.AskWait, org, machine, "ask", in)
	var res agentapi.AskResult
	if perr == nil && json.Unmarshal(raw, &res) != nil {
		perr = agentapi.Errorf("bad_reply", "the machine's answer could not be read")
	}
	s.answerMessage(org, kept, res.Answer, perr)
	return res.Answer, perr
}

// handleStart starts an agent on another machine. Only machines may: the target decides whether it lets
// the org start agents at all, and whose machines it takes them from, as it does for messages.
func (s *Server) handleStart(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in agentapi.StartRequest
	if !decode(w, r, &in) {
		return
	}
	if !agentapi.ValidMachineName(in.Machine) {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("%q is not a machine name", in.Machine))
		return
	}
	if strings.TrimSpace(in.Kind) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "name the agent to start, such as claude or codex")
		return
	}
	replyTo := c.session(in.Agent)
	if t := in.AppearWithin(); t < 0 || t > agentapi.MaxStartTimeout {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("the time for an agent to appear must be between 0 and %s", agentapi.MaxStartTimeout))
		return
	}
	wait := agentapi.StartWaitFor(in.AppearWithin())
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + time.Minute))
	out, perr := s.startOn(r.Context(), c.org, c.machine, replyTo, "", s.originOn(c, in.Machine), in, nil)
	s.recordMessage(r, c.org, c.actor(replyTo), in.Machine, "start", perr)
	if perr != nil {
		fail(w, perr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}

// startOn asks in.Machine to start an agent for asker, a machine, and its session replyTo if an agent
// asks, and returns the machine's answer. origin is who the machine is told asks; scope is the owner's standing approval the start runs under, if one does. It
// records who started the agent, for the starts that agent asks for in turn: requester when the server
// knows whose request it is (a hire's turn), else the person behind the asking agent.
func (s *Server) startOn(ctx context.Context, org, asker, replyTo, requester string, origin *agentapi.Origin, in agentapi.StartRequest, scope *agentapi.AuthorizedHireStart) (json.RawMessage, *agentapi.Error) {
	if in.Machine == "cloud" && s.cloud.Enabled(org) {
		if requester == "" {
			requester = s.store.Owner(org, asker)
		}
		return s.cloud.Launch(ctx, org, requester, asker, replyTo, in, in.Repo, in.Model)
	}
	if cloudName.MatchString(in.Machine) {
		return nil, agentapi.Errorf("forbidden", "start a new agent on cloud")
	}
	return s.startDaemon(ctx, org, asker, replyTo, requester, origin, in, scope)
}
func (s *Server) startDaemon(ctx context.Context, org, asker, replyTo, requester string, origin *agentapi.Origin, in agentapi.StartRequest, scope *agentapi.AuthorizedHireStart) (json.RawMessage, *agentapi.Error) {
	method := agentapi.CallStart
	var repos []string
	if in.Worktree != nil && agentapi.IsAgentMachine(asker) {
		for _, ext := range s.Extensions {
			if p, ok := ext.(interface {
				AgentRepos(string, string) ([]string, error)
			}); ok {
				allowed, err := p.AgentRepos(org, asker)
				if err != nil {
					return nil, agentapi.Errorf("forbidden", "the hire repository scope is unavailable")
				}
				if len(allowed) > 0 && !slices.Contains(allowed, "*") {
					repos = allowed
				}
				break
			}
		}
	}
	if scope != nil {
		method = agentapi.CallHireStart
	}
	began := time.Now()
	out, perr := s.callDaemon(ctx, agentapi.StartWaitFor(in.AppearWithin()), org, in.Machine, method, agentapi.LocalStart{
		Kind: in.Kind, Dir: in.Dir, Name: in.Name, Prompt: in.Prompt, Trust: in.Trust,
		ReplyTo: replyTo, Origin: origin, AllowedRepos: repos, HireScope: scope, StartOptions: in.StartOptions,
	})
	s.explainUnowned(org, in.Machine, perr)
	if perr != nil {
		// The agent may have been opened all the same, to show up later.
		if perr.Pane != "" {
			s.noteStarter(org, asker, replyTo, requester, in.Machine, began, agentapi.StartResult{Mux: perr.Mux, Pane: perr.Pane})
		}
		return nil, perr
	}
	var res agentapi.StartResult
	if json.Unmarshal(out, &res) == nil {
		s.noteStarter(org, asker, replyTo, requester, in.Machine, began, res)
	}
	return out, nil
}

// explainUnowned adds to a refused start or stop how to fix the usual reason for it on a server where
// people sign in: the machine lets its owner's machines in (--allow-start mine), but nobody has added it,
// so no machine counts as its owner's. Signing in from `cdrop web` on it makes it the person's.
func (s *Server) explainUnowned(org, machine string, perr *agentapi.Error) {
	if perr == nil || perr.Code != "forbidden" || len(s.Logins) == 0 || s.Tailnet || s.store.Owner(org, machine) != "" {
		return
	}
	list, err := s.store.Machines(org)
	if err != nil {
		return
	}
	for _, m := range list {
		if m.Name == machine && slices.Contains(m.AllowStart, agentapi.StartMine) {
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
	var in agentapi.StopRequest
	if !decode(w, r, &in) {
		return
	}
	if in.Timeout != nil && (*in.Timeout < 0 || *in.Timeout > agentapi.MaxStopTimeout) {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("the time for an agent to end must be between 0 and %s", agentapi.MaxStopTimeout))
		return
	}
	replyTo := c.session(in.Agent)
	if in.Target.ID == "" && !agentapi.ValidMachineName(in.Target.Machine) {
		writeError(w, http.StatusBadRequest, "bad_request", "name an agent ID, or the machine whose agents to stop")
		return
	}
	targets, ok := s.targets(w, c.org, in.Target, replyTo)
	if !ok {
		return
	}
	wait := agentapi.StopWaitFor(in.Timeout)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + time.Minute))
	results := make([]agentapi.StopResult, len(targets))
	var wg sync.WaitGroup
	for i, id := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			full, machine, session, err := s.resolveAgent(c.org, id)
			if err != nil {
				results[i] = agentapi.StopResult{ID: id, Error: agentapi.AsError(err)}
				return
			}
			id := full
			raw, perr := s.callFor(r.Context(), wait, c.org, machine, agentapi.CallStop, agentapi.LocalStop{ID: session, RemoveWorktree: in.RemoveWorktree, Force: in.Force, Timeout: in.Timeout, Origin: s.originOn(c, machine)})
			s.recordMessage(r, c.org, c.actor(replyTo), id, "stop", perr)
			s.explainUnowned(c.org, machine, perr)
			var res agentapi.StopResult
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
		results = slices.DeleteFunc(results, func(r agentapi.StopResult) bool { return r.Error != nil && r.Error.Code == "not_found" })
		if len(results) == 0 {
			writeError(w, http.StatusNotFound, "not_found", "no connected agent matches")
			return
		}
	}
	writeJSON(w, http.StatusOK, agentapi.StopResponse{Results: results})
}

// agentName is what people see an agent called: its session's name, or else its harness and session ID.
func (s *Server) agentName(org, id string) string {
	_, session, _ := agentapi.SplitID(id)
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

// handleSend sends a machine's or a mod's message: to whoever one word names, or to every connected main agent a
// filter matches.
func (s *Server) handleSend(w http.ResponseWriter, r *http.Request, c caller) {
	var in agentapi.SendRequest
	if !decode(w, r, &in) {
		return
	}
	a, to := s.author(r, c, in.From, in.Agent), cmp.Or(in.To, in.Target.ID)
	switch {
	case in.To != "" && !in.Target.IsZero():
		writeError(w, http.StatusBadRequest, "bad_request", "name who it is for one way: to, or a target")
		return
	case to == "" && in.Target.IsZero():
		writeError(w, http.StatusBadRequest, "bad_request", "name a target: a person, a group, an agent ID, or all, machine, cwd, or kind")
		return
	case in.IdempotencyKey != "" && (c.mod != nil || to == ""):
		writeError(w, http.StatusBadRequest, "bad_request", "an idempotency key is for a message from a machine to whoever one name stands for")
		return
	}
	if to != "" {
		once := ""
		if in.IdempotencyKey != "" {
			once = "machine\x00" + c.machine + "\x00" + in.IdempotencyKey
		}
		m := Message{Text: in.Text}
		if dest, ok := strings.CutPrefix(to, "report:"); ok {
			hire, route, _ := strings.Cut(dest, ":")
			machine, _, valid := agentapi.SplitID(hire)
			if !valid || !agentapi.IsAgentMachine(machine) || route == "" || a.replyTo == "" || c.mod != nil {
				fail(w, agentapi.Errorf("bad_request", "invalid report address"))
				return
			}
			a.reportRoute = route
			if once != "" {
				once += "\x00" + route
			}
			to = hire
		}
		if strings.HasPrefix(to, webPrefix) {
			if c.mod != nil || a.replyTo == "" {
				fail(w, agentapi.Errorf("not_found", "no web message to answer here"))
				return
			}
			id := strings.TrimPrefix(to, webPrefix)
			if _, perr := s.webReplyUser(c.org, a.replyTo, id); perr != nil {
				fail(w, perr)
				return
			}
			var perr *agentapi.Error
			m, perr = webMessage(in.Text, nil)
			if perr != nil {
				fail(w, perr)
				return
			}
			m.ReplyTo = id
			to = ""
		}
		sent, perr := s.sendTo(r.Context(), a, to, m, once)
		if perr != nil {
			fail(w, perr)
			return
		}
		writeJSON(w, http.StatusOK, sent)
		return
	}
	if !allowed(w, c, "send") {
		return
	}
	if perr := checkText(in.Text); perr != nil {
		fail(w, perr)
		return
	}
	if ids, ok := s.targets(w, c.org, in.Target, a.replyTo); ok {
		writeJSON(w, http.StatusOK, agentapi.SendResponse{Results: s.sendEach(r.Context(), a, ids, Message{Text: in.Text})})
	}
}

// targets are the agents a request names: one by its ID, or the connected main agents that match, except
// the one that asks. Subagents hear, and end, through theirs. When not ok, it has answered the request.
func (s *Server) targets(w http.ResponseWriter, org string, target agentapi.Selector, asker string) (ids []string, ok bool) {
	if target.ID != "" {
		if _, _, err := splitAgent(target.ID); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return nil, false
		}
		return []string{target.ID}, true
	}
	for _, a := range s.agents(org) {
		if a.Role == agentapi.RoleMain && a.Status != agentapi.StatusOffline && a.ID != asker && target.Matches(a) {
			ids = append(ids, a.ID)
		}
	}
	if len(ids) == 0 {
		writeError(w, http.StatusNotFound, "not_found", "no connected agent matches")
		return nil, false
	}
	return ids, true
}
