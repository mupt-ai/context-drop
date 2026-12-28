package orgserver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/corehost"
)

// The org's tools are what a hire does in an org: list its agents, read one, ask about one, message one,
// start or stop one, and read what agents said to each other. A message hands an agent its next prompt, so
// the machine that runs the agent still decides whether to take it (pool.AcceptMine).

// accessSend is the Access of a caller that may message agents; any other only reads.
const accessSend = "send"

// Caller is the hire that calls the org's tools.
type Caller struct {
	Org string
	sdk.ToolCaller
}

// requester is the person on whose behalf a hire acts: whoever its turn is for, or else its own person.
func (c Caller) requester() string { return cmp.Or(c.Requester, c.UserID) }

// hire is the machine of the hire.
func (c Caller) hire() string {
	machine, _, _ := pool.SplitID(c.ReplyTo)
	return machine
}

// from is the name the caller's messages arrive under, and its name in the activity log.
func (c Caller) from() string {
	if c.UserID != "" {
		return c.For + " via " + c.Name
	}
	return sender(c.Name, c.Machine)
}

// given reports whether a machine is one a caller was given: one of the machines named for it, and for
// a caller kept to its person's machines, one of those.
func (s *Server) given(c Caller) func(machine string) bool {
	known := map[string]bool{}
	return func(machine string) bool {
		if given, ok := known[machine]; ok {
			return given
		}
		if p := s.hirePolicy(c, machine); p.ID != "" {
			known[machine] = p.Read
		} else {
			known[machine] = (c.Machines == nil || slices.Contains(c.Machines, machine)) && (!c.Mine || s.store.Owns(c.Org, c.UserID, machine))
		}
		return known[machine]
	}
}

// startsInWait is how long a machine is given to say where a hire starts agents on it.
const startsInWait = 5 * time.Second

// AgentMachines lists the org's machines for a hire: whether it was given each, whether each lets it start
// agents, and in which folders, which it asks every connected machine that does. list_machines leaves out
// machines the hire can do nothing on and adds what is in each folder; the Console shows them all.
func (s *Server) AgentMachines(ctx context.Context, c Caller, console bool) []corehost.AgentMachine {
	machines, err := s.store.Machines(c.Org)
	if err != nil {
		return []corehost.AgentMachine{}
	}
	// Room for every one from the start: the asks below write into the list as it grows.
	out := make([]corehost.AgentMachine, 0, len(machines))
	given := s.given(c)
	var wg sync.WaitGroup
	for _, m := range machines {
		if pool.IsAgentMachine(m.Name) {
			continue
		}
		p := s.hirePolicy(c, m.Name)
		origin := s.startOrigin(c, m.Name)
		method, lets := pool.CallStartsIn, pool.MayStart(m.AllowStart, m.Name, origin)
		if p.ID != "" {
			method, lets = pool.CallHireStartsIn, p.Start != nil
		}
		lets = lets && (console || c.Starts)
		if !console && !given(m.Name) && (p.ID == "" || !lets) {
			continue
		}
		out = append(out, corehost.AgentMachine{Name: m.Name, AddedBy: m.AddedBy, AddedByID: m.AddedByID, Online: m.Online, Given: given(m.Name), Lets: lets})
		at := &out[len(out)-1]
		if !at.Lets || !at.Online {
			continue
		}
		wg.Go(func() {
			raw, perr := s.callFor(ctx, startsInWait, c.Org, at.Name, method, pool.LocalStartsIn{Origin: origin, Details: !console, HireScope: p.Start})
			var place pool.StartPlace
			switch {
			case perr != nil && perr.Code == "forbidden":
				at.Lets = false
			case perr == nil && json.Unmarshal(raw, &place) == nil:
				at.Folders, at.Named = place.Folders, place.Named
				if !console {
					at.FolderDetails = place.FolderDetails
				}
				if at.Folders == nil {
					at.Folders = []string{}
				}
			}
		})
	}
	wg.Wait()
	return out
}

// originOf is who the receiving machine is told a hire's message comes from, for it to accept or refuse:
// the hire's person, and whether they added that machine, or else the hire's own machine.
func (s *Server) originOf(c Caller, machine string) *pool.Origin {
	o := &pool.Origin{Machine: c.Machine}
	if c.UserID != "" {
		o = &pool.Origin{Person: c.For, Owner: c.UserID, SameOwner: s.store.Owns(c.Org, c.UserID, machine)}
	}
	if pool.IsAgentMachine(machine) {
		// A hire binds whoever the caller acts for to the turn the message starts.
		o.Requester = c.requester()
	}
	return o
}

// mayControl says why a hire may not start or stop agents on machine, or nil when it may ask the machine to.
func (s *Server) mayControl(c Caller, machine string, given func(string) bool) error {
	switch {
	case !c.Starts:
		return fmt.Errorf("%s cannot start or stop agents", c.Name)
	case !pool.ValidMachineName(machine):
		return fmt.Errorf("%q is not a machine name; list_agents shows the machines' names", machine)
	case !given(machine):
		return fmt.Errorf("%s was not given machine %s; request access in Hire Settings", c.Name, machine)
	case s.hirePolicy(c, machine).ID != "":
		return fmt.Errorf("%s's scoped hire policy on %s does not authorize control of existing terminals", c.Name, machine)
	}
	return nil
}

// startOrigin is who machine is told asks to start or stop an agent on it: the hire's own machine, and for
// one that speaks for a person, that person, so a machine that lets its owner's machines start agents lets
// its owner's own agent.
func (s *Server) startOrigin(c Caller, machine string) *pool.Origin {
	o := &pool.Origin{Machine: c.hire(), Owner: c.UserID, Agent: c.ReplyTo, ByName: c.ByName}
	if c.UserID != "" {
		o.SameOwner = s.store.Owns(c.Org, c.UserID, machine)
	}
	return o
}

// startRefused adds to a machine's refusal how its owner lets the caller in, which the caller can pass on.
func startRefused(perr *pool.Error, machine string) error {
	if perr.Code != "forbidden" {
		return perr
	}
	return fmt.Errorf("%s. Request access in Hire Settings for %s", perr.Message, machine)
}

// logMessage records a caller's message or question in the activity log.
func (s *Server) logMessage(c Caller, to, kind string, perr *pool.Error) {
	s.recordMessage(nil, c.Org, c.from(), to, kind, perr)
}

const (
	// askToolWait is how long ask_agent gives a machine to answer: whoever asked the hire is waiting on it,
	// with other agents still to look at. The machine is told, and stops then; askToolGrace is what the
	// server waits past that to hear it say so.
	askToolWait  = 90 * time.Second
	askToolGrace = 15 * time.Second
	// readDefault is how many messages read_agent returns when not told how many, and readMax how
	// much text: a hire has other things to keep in mind than one agent's whole transcript.
	readDefault = 10
	readMax     = 40000
	// subagentShown is how long a subagent is listed after it last did anything.
	subagentShown = time.Hour
)

// CallTool runs one of the org's tools for a hire, and returns what the tool says. A refusal is an error
// whose text is meant for the hire.
func (s *Server) CallTool(ctx context.Context, c Caller, name string, args json.RawMessage) (string, error) {
	switch name {
	case "list_agents":
		return s.toolListAgents(c, args)
	case "list_people":
		return s.toolListPeople(c, args)
	case "list_machines":
		return s.listMachines(ctx, c), nil
	case "list_sessions":
		return s.toolListSessions(ctx, c, args)
	case "read_agent":
		return s.toolReadAgent(ctx, c, args)
	case "ask_agent":
		return s.toolAskAgent(ctx, c, args)
	case "send_to_agent":
		return s.toolSendToAgent(ctx, c, args)
	case "agent_messages":
		return s.toolAgentMessages(c, args)
	case "peek_pane":
		return s.toolPeekPane(ctx, c, args)
	case "send_keys":
		return s.toolSendKeys(ctx, c, args)
	case "start_agent":
		return s.toolStartAgent(ctx, c, args)
	case "stop_agent":
		return s.toolStopAgent(ctx, c, args)
	}
	return "", fmt.Errorf("no tool named %s", name)
}

// readable resolves an agent a hire was given to read. Whether an agent is there is no answer to a hire
// that may not read it.
func (s *Server) readable(c Caller, id string) (full, machine, session string, err error) {
	if machine, _, err = splitAgent(id); err != nil {
		return "", "", "", err
	}
	if !s.given(c)(machine) {
		return "", "", "", fmt.Errorf("%s was not given machine %s", c.Name, machine)
	}
	return s.resolveAgent(c.Org, id)
}

func (s *Server) toolListAgents(c Caller, args json.RawMessage) (string, error) {
	var in struct {
		pool.Selector
		StartedBy string `json:"started_by"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	in.ID, in.All = "", false
	if in.StartedBy == "me" {
		in.StartedBy = c.ReplyTo
	}
	snapshot, given := s.agents(c.Org), s.given(c)
	f, err := s.listFleet(c.Org, snapshot, given, c.ReplyTo, in.StartedBy)
	if err != nil {
		return "", err
	}
	return listAgents(c.Org, snapshot, in.Selector, given, f, s.ownerOf(c.Org)), nil
}

func (s *Server) toolListPeople(c Caller, args json.RawMessage) (string, error) {
	var in pool.PeopleRequest
	_ = json.Unmarshal(args, &in)
	people, err := s.people(c.Org, c.Machine)
	if err != nil {
		return "", err
	}
	given := s.given(c)
	for i := range people {
		people[i].You = people[i].ID == c.requester()
		// The agents a hire may not read are not told of, even as someone's.
		people[i].Agents = slices.DeleteFunc(people[i].Agents, func(a pool.Owned) bool {
			machine, _, _ := strings.Cut(a.ID, "/")
			return !given(machine)
		})
	}
	if in.Person != "" {
		p, err := findPerson(c.Org, people, in.Person)
		if err != nil {
			return "", err
		}
		people = []pool.Person{p}
	}
	return peopleText(c.Org, people), nil
}

func (s *Server) toolListSessions(ctx context.Context, c Caller, args json.RawMessage) (string, error) {
	var in struct {
		Machine string `json:"machine"`
	}
	_ = json.Unmarshal(args, &in)
	p := s.hirePolicy(c, in.Machine)
	if err := s.mayStart(c, in.Machine, s.given(c), p); err != nil {
		return "", err
	}
	method := pool.CallSessions
	if p.Start != nil {
		method = pool.CallHireSessions
	}
	raw, perr := s.callFor(ctx, sessionsWait, c.Org, in.Machine, method, pool.LocalSessions{Origin: s.startOrigin(c, in.Machine), HireScope: p.Start})
	if perr != nil {
		return "", startRefused(perr, in.Machine)
	}
	var out pool.SessionsResult
	_ = json.Unmarshal(raw, &out)
	return sessionsText(in.Machine, out), nil
}

func (s *Server) toolReadAgent(ctx context.Context, c Caller, args json.RawMessage) (string, error) {
	var in struct {
		ID    string  `json:"id"`
		Last  float64 `json:"last"`
		After string  `json:"after"`
	}
	_ = json.Unmarshal(args, &in)
	_, machine, session, err := s.readable(c, in.ID)
	if err != nil {
		return "", err
	}
	opts := pool.ReadOptions{Last: int(in.Last), After: in.After, All: in.After != "", Tools: pool.ToolsShown}
	if opts.Last <= 0 && opts.After == "" {
		opts.Last = readDefault
	}
	raw, perr := s.call(ctx, c.Org, machine, "read", pool.LocalRead{ID: session, ReadOptions: opts, Origin: s.originOf(c, machine)})
	if perr != nil {
		return "", perr
	}
	var out pool.ReadResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("the machine's answer could not be read")
	}
	return transcript(out), nil
}

// toolAskAgent has a copy of an agent answer from its transcript, on its own machine, so asking is a read.
func (s *Server) toolAskAgent(ctx context.Context, c Caller, args json.RawMessage) (string, error) {
	var in struct{ ID, Question string }
	_ = json.Unmarshal(args, &in)
	id, machine, session, err := s.readable(c, in.ID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(in.Question) == "" {
		return "", fmt.Errorf("the question is empty")
	}
	raw, perr := s.callFor(ctx, askToolWait+askToolGrace, c.Org, machine, "ask", pool.LocalAsk{ID: session, Question: in.Question, From: c.from(),
		Origin: s.originOf(c, machine), WaitMS: askToolWait.Milliseconds()})
	s.logMessage(c, id, "ask", perr)
	if perr != nil && perr.Code == "timeout" {
		// Out of time, on the machine or on the way to it; an ask that went wrong says why itself.
		return "", fmt.Errorf("%s; read_agent shows its latest messages at once", perr.Message)
	}
	if perr != nil {
		return "", perr
	}
	var out pool.AskResult
	_ = json.Unmarshal(raw, &out)
	return out.Answer, nil
}

// toolSendToAgent hands an agent a message as its next prompt. What it answers comes to the hire as a
// message of its own.
func (s *Server) toolSendToAgent(ctx context.Context, c Caller, args json.RawMessage) (string, error) {
	var in struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(args, &in)
	if c.Access != accessSend {
		return "", fmt.Errorf("%s is read-only here: it cannot message agents", c.Name)
	}
	if strings.TrimSpace(in.Text) == "" {
		return "", fmt.Errorf("the message is empty")
	}
	// The machines a hire was given are people's, so it messages another hire whichever those are. The
	// other decides whether it takes the message (hires.runner.admits), and nothing here lets it be read.
	machine, _, err := splitAgent(in.ID)
	if err != nil {
		return "", err
	}
	if !pool.IsAgentMachine(machine) && !s.given(c)(machine) {
		return "", fmt.Errorf("%s was not given machine %s", c.Name, machine)
	}
	id, machine, _, err := s.resolveAgent(c.Org, in.ID)
	switch {
	case err != nil:
		return "", err
	case machine == c.hire():
		return "", fmt.Errorf("that is you")
	}
	from := s.members(c.Org)(c.ReplyTo)
	from.Name = c.from()
	res := s.sendEach(ctx, author{org: c.Org, Member: from, from: c.from(), replyTo: c.ReplyTo, via: viaTools,
		origin: func(machine string) *pool.Origin { return s.originOf(c, machine) }}, []string{id}, Message{Text: in.Text})[0]
	if res.Error != nil {
		return "", res.Error
	}
	return "Delivered to " + id + ".", nil
}

func (s *Server) toolAgentMessages(c Caller, args json.RawMessage) (string, error) {
	var in struct {
		Query string  `json:"query"`
		Limit float64 `json:"limit"`
	}
	_ = json.Unmarshal(args, &in)
	return s.agentMessages(c.Org, in.Query, int(in.Limit), s.given(c))
}

func (s *Server) toolPeekPane(ctx context.Context, c Caller, args json.RawMessage) (string, error) {
	var in pool.PeekRequest
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	if _, _, err := paneAgent(in.ID); err != nil {
		return "", err
	}
	_, machine, session, err := s.readable(c, in.ID)
	if err != nil {
		return "", err
	}
	out, perr := s.peek(ctx, c.Org, machine, session, in.Lines)
	if perr != nil {
		return "", perr
	}
	return out.Screen, nil
}

func (s *Server) toolSendKeys(ctx context.Context, c Caller, args json.RawMessage) (string, error) {
	var in pool.KeysRequest
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	if err := pool.ValidatePaneKey(in.Key); err != nil {
		return "", err
	}
	machine, session, err := paneAgent(in.ID)
	if err != nil {
		return "", err
	}
	if err := s.mayControl(c, machine, s.given(c)); err != nil {
		return "", err
	}
	perr := s.press(ctx, c.Org, machine, session, in.Key, s.startOrigin(c, machine))
	s.logMessage(c, in.ID, "keys", perr)
	if perr != nil {
		return "", startRefused(perr, machine)
	}
	return "Sent " + in.Key + " to " + in.ID + ".", nil
}

func (s *Server) toolStartAgent(ctx context.Context, c Caller, args json.RawMessage) (string, error) {
	var in struct {
		Machine  string             `json:"machine"`
		Harness  string             `json:"harness"`
		Worktree *pool.WorktreeSpec `json:"worktree"`
		Cwd      string             `json:"cwd"`
		Name     string             `json:"name"`
		Prompt   string             `json:"prompt"`
		Session  string             `json:"session"`
		// Launcher, LauncherArgs, and Args are as pool.StartOptions has them: a launcher by name and
		// words for it and for the agent, each passed as written.
		Launcher     string   `json:"launcher"`
		LauncherArgs []string `json:"launcher_args"`
		Args         []string `json:"args"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", fmt.Errorf("start_agent: %v", err)
	}
	p := s.hirePolicy(c, in.Machine)
	err := s.mayStart(c, in.Machine, s.given(c), p)
	switch {
	case err != nil:
		return "", err
	case strings.TrimSpace(in.Harness) == "":
		return "", fmt.Errorf("name the agent to start, such as claude or codex")
	case !pool.HasName(in.Name):
		return "", fmt.Errorf("name the agent: a short Title Case name for the task, shown as the tab's label, like \"Fix Login Redirect\"")
	case strings.TrimSpace(in.Prompt) == "":
		return "", fmt.Errorf("the prompt is empty: it is all the new agent knows")
	}
	if err := pool.ValidLauncher(in.Launcher, in.LauncherArgs); err != nil {
		return "", err
	}
	// The machine starts it its own way: its multiplexer, and its command unless a launcher is named. A
	// hire never writes a command line, only which of the multiplexer's sessions gets the new window, a
	// launcher by name, and words for it and the agent, which the machine holds to its owner's say
	// (local.Shared.Start).
	req := pool.StartRequest{Machine: in.Machine, Kind: strings.ToLower(strings.TrimSpace(in.Harness)), Dir: in.Cwd, Name: in.Name, Prompt: in.Prompt, Trust: true,
		StartOptions: pool.StartOptions{Worktree: in.Worktree, Session: strings.TrimSpace(in.Session), Launcher: in.Launcher, LauncherArgs: in.LauncherArgs, Args: in.Args}}
	// On a machine someone else owns, its owner approves the start first.
	restore, err := s.startApproval(c, req, p.ID)
	if err != nil {
		s.logMessage(c, in.Machine, "start", pool.Errorf("approval_required", "%v", err))
		return "", err
	}
	return s.finishStart(ctx, c, req, p.ID, restore)
}

func (s *Server) toolStopAgent(ctx context.Context, c Caller, args json.RawMessage) (string, error) {
	var in struct {
		ID             string `json:"id"`
		Force          bool   `json:"force"`
		RemoveWorktree bool   `json:"remove_worktree"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", fmt.Errorf("stop_agent: %w", err)
	}
	machine, _, err := splitAgent(in.ID)
	if err != nil {
		return "", err
	}
	if err := s.mayControl(c, machine, s.given(c)); err != nil {
		return "", err
	}
	id, machine, session, err := s.resolveAgent(c.Org, in.ID)
	if err != nil {
		return "", err
	}
	raw, perr := s.callFor(ctx, pool.StopWaitFor(nil), c.Org, machine, pool.CallStop, pool.LocalStop{ID: session, RemoveWorktree: in.RemoveWorktree, Force: in.Force, Origin: s.startOrigin(c, machine)})
	s.logMessage(c, id, "stop", perr)
	if perr != nil {
		return "", startRefused(perr, machine)
	}
	var out pool.StopResult
	_ = json.Unmarshal(raw, &out)
	if !out.Stopped {
		return fmt.Sprintf("Asked %s to stop (%s), but it was still running when the wait ended.", in.ID, cmp.Or(out.How, "stop")), nil
	}
	return "Stopped " + in.ID + "." + out.CleanupText(), nil
}

// ToolWait is the longest a tool may take to answer, for whoever must keep a connection open for it: a
// start.
func (s *Server) ToolWait() time.Duration { return pool.StartWait + time.Minute }

// splitAgent splits an agent's full ID, or takes the machine of a hire's name (agent-ops), with no
// session: resolveAgent finds the agent that has the name now.
func splitAgent(id string) (machine, session string, err error) {
	if pool.IsAgentAddress(id) {
		return id, "", nil
	}
	machine, session, ok := pool.SplitID(id)
	if !ok {
		return "", "", pool.Errorf("bad_request", "%q is not an agent ID like laptop/cc-1a2b3c4d or agent-ops; list_agents gives them", id)
	}
	return machine, session, nil
}

// resolveAgent returns the full ID of the agent id names, and its machine and session. It fails with not_found
// for a hire that is gone, even when another has its name now.
func (s *Server) resolveAgent(org, id string) (full, machine, session string, err error) {
	if !isAgent(id) {
		if ids, perr := s.resolve(org, "", id); perr == nil && len(ids) == 1 && isAgent(ids[0]) {
			id = ids[0]
		}
	}
	at, err := s.store.sessions(org, []string{id})
	if err != nil {
		return "", "", "", err
	}
	if id = at[0]; strings.HasPrefix(id, agentPrefix) {
		return "", "", "", pool.Errorf("not_found", "no agent has the ID %s", id)
	}
	if _, _, err := splitAgent(id); err != nil {
		return "", "", "", err
	}
	full, perr := s.address(org, id)
	if perr != nil {
		return "", "", "", perr
	}
	machine, session, ok := pool.SplitID(full)
	if !ok {
		return "", "", "", pool.Errorf("bad_request", "%q is not an agent ID like laptop/cc-1a2b3c4d or agent-ops; list_agents gives them", id)
	}
	return full, machine, session, nil
}

// finishStart executes a validated start_agent request on its target machine, logs it, restores any spent
// approval if the machine refused before starting, and formats the result for the requesting agent.
func (s *Server) finishStart(ctx context.Context, c Caller, req pool.StartRequest, generation string, restore func()) (string, error) {
	p := s.hirePolicy(c, req.Machine)
	if p.ID != generation || p.ID != "" && p.Start == nil {
		return "", fmt.Errorf("machine access changed; nothing started. Ask for a new start")
	}
	res, perr := s.startOn(ctx, c.Org, c.hire(), c.ReplyTo, c.requester(), s.startOrigin(c, req.Machine), req, p.Start)
	s.logMessage(c, req.Machine, "start", perr)
	if perr != nil {
		if refusedBeforeStart(perr) && ctx.Err() == nil {
			// The machine turned the start down before opening anything: an approval this start spent is the
			// same call's again. A start that timed out or lost its machine may have begun, and keeps it spent.
			restore()
		}
		return "", startRefused(perr, req.Machine)
	}
	var out pool.StartResult
	_ = json.Unmarshal(res, &out)
	stop := " Stop it with stop_agent when its work is done, which closes its window."
	if p.Start != nil {
		// Scoped launch consent does not include stopping terminals, even new ones.
		stop = " Ask the machine owner to stop it when done; scoped launch access cannot close terminals."
	}
	if out.ID == "" {
		text := fmt.Sprintf("Started %s on %s%s, but it had not shown up when the wait ended (%s). list_agents will show it once it has.", req.Kind, req.Machine, inPlace(out)+out.Description(), cmp.Or(out.Status, "starting"))
		if out.Status == pool.LaunchNotRegistered || out.Status == pool.LaunchWaitingForSetup {
			if !out.Sent {
				text += " Prompt delivery was not confirmed."
			}
			if out.Screen != "" {
				text += "\n\nLast screen lines:\n" + out.Screen
			}
		}
		if p.Start != nil {
			text += stop
		}
		return text, nil
	}
	text := "Started " + out.ID + inPlace(out) + launchedBy(req.Kind, req.Launcher, req.LauncherArgs) + out.Description() + "."
	if out.Sent {
		text += " It has the prompt, and what it sends back comes to you as a message."
	} else {
		text += " The prompt was not delivered: send it with message_agent."
	}
	return text + stop, nil
}

// refusedBeforeStart reports whether a failed start is one the machine refused before starting anything:
// one it was told nothing of, or turned down, as opposed to one cut off on the way, which may have begun.
func refusedBeforeStart(perr *pool.Error) bool {
	if perr.Pane != "" {
		return false
	}
	switch perr.Code {
	case "forbidden", "bad_request", "folder", "unsupported", "launcher_missing", "not_found":
		return true
	}
	return false
}
