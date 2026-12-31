package orgserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/mods"
	"contextdrop.dev/context-drop/legacy/services/server/corehost"
)

// The org's tools are what a hire does in an org: list its agents, read one, ask about one, message one,
// start or stop one, and read what agents said to each other. A message hands an agent its next prompt, so
// the machine that runs the agent still decides whether to take it (agentapi.AcceptMine).

// Caller is the hire that calls the org's tools.
type Caller struct {
	Org string
	sdk.ToolCaller
}

// onlyMessages reports whether the hire is on a message that came with an API key that may do no more than message.
func (c Caller) onlyMessages() bool { return c.Keyed && c.Requester == "" }

// hire is the machine of the hire.
func (c Caller) hire() string {
	machine, _, _ := agentapi.SplitID(c.ReplyTo)
	return machine
}

// from is the name the caller's messages arrive under, and its name in the activity log.
func (c Caller) from() string { return sender(c.Name, c.hire()) }

// given reports whether a machine is one a caller was given.
func (s *Server) given(c Caller) func(machine string) bool {
	known := map[string]bool{}
	return func(machine string) bool {
		if given, ok := known[machine]; ok {
			return given
		}
		if p := s.hirePolicy(c, machine); p.ID != "" {
			known[machine] = p.Read
		} else {
			known[machine] = c.Machines == nil || slices.Contains(c.Machines, machine)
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
		if agentapi.IsAgentMachine(m.Name) {
			continue
		}
		p := s.hirePolicy(c, m.Name)
		origin := startOrigin(c)
		method, lets := agentapi.CallStartsIn, agentapi.MayStart(m.AllowStart, m.Name, origin)
		if p.ID != "" {
			method, lets = agentapi.CallHireStartsIn, p.Start != nil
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
			raw, perr := s.callFor(ctx, startsInWait, c.Org, at.Name, method, agentapi.LocalStartsIn{Origin: origin, Details: !console, HireScope: p.Start})
			var place agentapi.StartPlace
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

// originOf is who the receiving machine is told a hire's message comes from, for it to accept or refuse: the hire's
// own machine.
func originOf(c Caller, machine string) *agentapi.Origin {
	o := &agentapi.Origin{Machine: c.hire()}
	if agentapi.IsAgentMachine(machine) {
		// A hire binds whoever the caller acts for to the turn the message starts.
		o.Requester, o.Org = c.Requester, !c.Outside
	}
	return o
}

// mayControl says why a hire may not start or stop agents on machine, or nil when it may ask the machine to.
func (s *Server) mayControl(c Caller, machine string, given func(string) bool) error {
	switch {
	case !c.Starts:
		return fmt.Errorf("%s cannot start or stop agents", c.Name)
	case !agentapi.ValidMachineName(machine):
		return fmt.Errorf("%q is not a machine name; members shows the machines' names", machine)
	case !given(machine):
		return fmt.Errorf("%s was not given machine %s; request access in Hire Settings", c.Name, machine)
	case s.hirePolicy(c, machine).ID != "":
		return fmt.Errorf("%s's scoped hire policy on %s does not authorize control of existing terminals", c.Name, machine)
	}
	return nil
}

// mayHandle is mayControl for an agent that is running, to stop it or press its keys, which can answer what it asks. A
// start by a key that may only message is its machine's owner's to approve; nobody is asked about these.
func (s *Server) mayHandle(c Caller, machine string) error {
	if c.onlyMessages() {
		return fmt.Errorf("this message came with an API key that may only message, so nothing is stopped or pressed for it")
	}
	return s.mayControl(c, machine, s.given(c))
}

// startOrigin is who a machine is told asks to start or stop an agent on it: the hire.
func startOrigin(c Caller) *agentapi.Origin {
	return &agentapi.Origin{Machine: c.hire(), Agent: c.ReplyTo, ByName: c.ByName}
}

// startRefused adds to a machine's refusal how its owner lets the caller in, which the caller can pass on.
func startRefused(perr *agentapi.Error, machine string) error {
	if perr.Code != "forbidden" {
		return perr
	}
	return fmt.Errorf("%s. Request access in Hire Settings for %s", perr.Message, machine)
}

// logMessage records a caller's message or question in the activity log.
func (s *Server) logMessage(c Caller, to, kind string, perr *agentapi.Error) {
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
	case "members":
		return s.toolMembers(c, args)
	case "list_machines":
		return s.listMachines(ctx, c), nil
	case "list_sessions":
		return s.toolListSessions(ctx, c, args)
	case "read_agent":
		return s.toolReadAgent(ctx, c, args)
	case "ask_agent":
		return s.toolAskAgent(ctx, c, args)
	case "send":
		return s.toolSend(ctx, c, args)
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

// toolMembers lists who is in the org: its people and groups, and the agents on the machines the hire was given.
func (s *Server) toolMembers(c Caller, args json.RawMessage) (string, error) {
	var in struct {
		agentapi.Selector
		StartedBy string `json:"started_by"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	in.ID, in.All = "", false
	others, err := s.peopleAndGroups(c.Org, c.Requester)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, m := range others {
		if in.StartedBy != "" || !in.Matches(m.Agent) {
			continue
		}
		line := m.ID + " · " + m.Kind
		if m.Kind == agentapi.KindPerson { // who is in a group may be an agent the hire was not given
			line += " · " + m.Name + " · " + m.Owner.Email
		}
		if m.You {
			line += " · who you are working for now"
		}
		lines = append(lines, line)
	}
	people := strings.Join(lines, "\n")
	if in.Kind == agentapi.KindPerson || in.Kind == agentapi.KindGroup {
		return cmp.Or(people, "There is no "+in.Kind+" in "+c.Org+"."), nil
	}
	if in.StartedBy == "me" {
		in.StartedBy = c.ReplyTo
	}
	snapshot, given := s.agents(c.Org), s.given(c)
	f, err := s.listFleet(c.Org, snapshot, given, c.ReplyTo, in.StartedBy)
	if err != nil {
		return "", err
	}
	agents := listAgents(c.Org, snapshot, in.Selector, given, f, s.ownerOf(c.Org))
	if people == "" {
		return agents, nil
	}
	return people + "\n\n" + agents, nil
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
	method := agentapi.CallSessions
	if p.Start != nil {
		method = agentapi.CallHireSessions
	}
	raw, perr := s.callFor(ctx, sessionsWait, c.Org, in.Machine, method, agentapi.LocalSessions{Origin: startOrigin(c), HireScope: p.Start})
	if perr != nil {
		return "", startRefused(perr, in.Machine)
	}
	var out agentapi.SessionsResult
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
	opts := agentapi.ReadOptions{Last: int(in.Last), After: in.After, All: in.After != "", Tools: agentapi.ToolsShown}
	if opts.Last <= 0 && opts.After == "" {
		opts.Last = readDefault
	}
	raw, perr := s.call(ctx, c.Org, machine, "read", agentapi.LocalRead{ID: session, ReadOptions: opts, Origin: originOf(c, machine)})
	if perr != nil {
		return "", perr
	}
	var out agentapi.ReadResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("the machine's answer could not be read")
	}
	return transcript(out), nil
}

// toolAskAgent has a copy of an agent answer from its transcript, on its own machine, so asking is a read.
func (s *Server) toolAskAgent(ctx context.Context, c Caller, args json.RawMessage) (string, error) {
	base := mods.Base{Ask: func(ctx context.Context, in agentapi.AskRequest) (agentapi.AskResult, error) {
		id, machine, session, err := s.readable(c, in.ID)
		if err != nil {
			return agentapi.AskResult{}, err
		}
		raw, perr := s.callFor(ctx, askToolWait+askToolGrace, c.Org, machine, "ask", agentapi.LocalAsk{ID: session, Question: in.Question, From: c.from(),
			Origin: originOf(c, machine), WaitMS: askToolWait.Milliseconds()})
		s.logMessage(c, id, "ask", perr)
		if perr != nil && perr.Code == "timeout" {
			// Out of time, on the machine or on the way to it; an ask that went wrong says why itself.
			return agentapi.AskResult{}, fmt.Errorf("%s; read_agent shows its latest messages at once", perr.Message)
		}
		if perr != nil {
			return agentapi.AskResult{}, perr
		}
		var out agentapi.AskResult
		_ = json.Unmarshal(raw, &out)
		return out, nil
	}}
	out, err := base.Call(ctx, "base:ask", args, 0)
	if err != nil {
		return "", err
	}
	return out.(agentapi.AskResult).Answer, nil
}

// maxPeerText is the longest message one hire sends another, in bytes.
const maxPeerText = 16 << 10

// maySendTo says why a hire may not send a message of size bytes to a member or place, or nil. The machines it was given
// are people's, so it messages another hire whichever those are.
func (s *Server) maySendTo(c Caller, id string, size int) error {
	to, what := "", id
	switch {
	case agentapi.IsPersonID(id):
		to, what = hireapi.SendPeople, "people"
	case isAgent(id):
		to, what = hireapi.SendAgents, "agents"
	default:
		if ext, ok := s.registry().Owns(c.Org, id); ok {
			to = ext.Manifest().Name
		}
	}
	machine, _, _ := splitAgent(id)
	hire := agentapi.IsAgentMachine(machine)
	switch {
	case !slices.Contains(c.Sends, to):
		return fmt.Errorf("%s was not given leave to message %s", c.Name, what)
	case id == c.ReplyTo || hire && machine == c.hire():
		return fmt.Errorf("that is you")
	case hire && c.onlyMessages(): // or that one would do for it what this one may not
		return fmt.Errorf("this message came with an API key that may only message, so no other hire is messaged for it")
	case hire && size > maxPeerText:
		return fmt.Errorf("the message is %d bytes, and one to a hire may be %d at most", size, maxPeerText)
	case to == hireapi.SendAgents && !hire && !s.given(c)(machine):
		return fmt.Errorf("%s was not given machine %s", c.Name, machine)
	}
	return nil
}

// resolveOrgPeople resolves typed only when it names an org person ("me", handle, or person ID)
// or an org group, returning matched=false for agents, hires, channels, or unknown names.
func (s *Server) resolveOrgPeople(org, me, typed string) (ids []string, matched bool, perr *agentapi.Error) {
	typed = strings.TrimSpace(typed)
	id, name := typed, strings.ToLower(typed)
	if name == "me" {
		if me == "" {
			return nil, true, agentapi.Errorf("not_found", "nobody in %s added this machine, so it is nobody's", org)
		}
		id = me
	} else if member, err := s.named(org, name); err != nil {
		return nil, true, agentapi.AsError(err)
	} else if member != "" {
		id = member
	}
	switch {
	case agentapi.IsPersonID(id) && s.store.Role(org, id) != "":
		return []string{id}, true, nil
	case strings.HasPrefix(id, groupPrefix):
		groups, err := s.store.Groups(org)
		if err != nil {
			return nil, true, agentapi.AsError(err)
		}
		if i := slices.IndexFunc(groups, func(g Group) bool { return g.ID == id }); i >= 0 {
			members, err := s.store.sessions(org, groups[i].Members)
			if err != nil {
				return nil, true, agentapi.AsError(err)
			}
			return members, true, nil
		}
	}
	return nil, false, nil
}

func (s *Server) personHandle(org, userID string) string {
	var handle string
	_ = s.store.db.QueryRow(`SELECT name FROM names WHERE org = ? AND member = ?`, org, userID).Scan(&handle)
	return handle
}

// personAppTarget resolves an org person to a send target owned by ext (app):
// first using their verified link for app, then falling back to ext's optional AppTargeter
// with that person's own handle or name (never a group name or ID).
func (s *Server) personAppTarget(org, userID, app string, ext sdk.Binding) (string, error) {
	links, err := s.store.Links(org, userID)
	if err != nil {
		return "", err
	}
	for _, l := range links {
		if l.Verified > 0 && l.Channel == app && ext.Owns(l.address) {
			return l.address, nil
		}
	}
	if targeter, ok := ext.InProcess().(sdk.AppTargeter); ok {
		who := cmp.Or(s.personHandle(org, userID), s.store.nameOf(userID))
		if cand := targeter.AppTarget(who, true); cand != "" && ext.Owns(cand) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("%s has no verified %s link", s.store.nameOf(userID), app)
}

// appChannelExists reports whether cand is an existing channel on ext.
// Only an explicit "not_found" error proves the channel does not exist; any other
// lookup error is returned so transient failures never bypass disambiguation.
func appChannelExists(ctx context.Context, ext sdk.Binding, org, cand string) (bool, error) {
	if cand == "" || !ext.Owns(cand) {
		return false, nil
	}
	src, ok := ext.InProcess().(sdk.Source)
	if !ok {
		return false, nil
	}
	places, err := src.Places(ctx, org, []string{cand})
	if err == nil {
		return len(places) == 1, nil
	}
	var perr *agentapi.Error
	if errors.As(err, &perr) && perr.Code == "not_found" {
		return false, nil
	}
	return false, err
}

func resolveAppTarget(ext sdk.Binding, app, target string) string {
	if targeter, ok := ext.InProcess().(sdk.AppTargeter); ok {
		return targeter.AppTarget(target, false)
	}
	if cand := app + ":" + target; ext.Owns(cand) {
		return cand
	}
	return ""
}

const sendAppConsole = "console"

// toolSend sends a hire's message to whoever to names, as anyone's is sent, where the hire was given leave to send. It
// learns nothing of a hire that does not take its messages, not even that it is there.
func (s *Server) toolSend(ctx context.Context, c Caller, args json.RawMessage) (string, error) {
	var in hireSend
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	in.To = strings.TrimSpace(in.To)
	if in.To == "" {
		return "", errors.New("name who or where the message is for")
	}
	if c.Several && strings.EqualFold(in.To, "me") {
		return "", errors.New("you are working on messages from more than one sender: name the person you mean")
	}
	var result string
	base := mods.Base{Deliver: func(ctx context.Context, d mods.Delivery) (agentapi.SendResponse, error) {
		var err error
		result, err = s.deliverHire(ctx, c, in, d)
		return agentapi.SendResponse{}, err
	}}
	raw, err := json.Marshal(agentapi.SendRequest{To: in.To, Text: in.Text})
	if err != nil {
		return "", err
	}
	_, err = base.Call(ctx, "base:send", raw, 0)
	return result, err
}

type hireSend struct {
	Files []webFile `json:"files"`
	To    string    `json:"to"`
	App   string    `json:"app"`
	Text  string    `json:"text"`
}

// The host applies the hire's app grants and turn-specific reply provenance.
func (s *Server) deliverHire(ctx context.Context, c Caller, in hireSend, d mods.Delivery) (string, error) {
	app := strings.ToLower(strings.TrimSpace(in.App))

	m := Message{Text: in.Text}
	var may, refused []string
	recipients := make(map[string]string)
	untaken := fmt.Errorf("%s did not take the message: nobody by that name or ID takes messages from you, or it is not running right now", in.To)

	switch {
	case app == "" || app == sendAppConsole:
		if d.ReplyID != "" {
			id := d.ReplyID
			if c.Keyed {
				return "", errors.New("this turn cannot answer a web message")
			}
			// The answer goes to whoever sent that message, which need not be the one the turn began with.
			user, perr := s.webReplyUser(c.Org, c.ReplyTo, id)
			if perr != nil {
				return "", perr
			}
			m, perr = webMessage(in.Text, in.Files)
			if perr != nil {
				return "", perr
			}
			m.ReplyTo = id
			in.To, in.Text = user, m.Text
		} else if app == sendAppConsole {
			var perr *agentapi.Error
			m, perr = webMessage(in.Text, in.Files)
			if perr != nil {
				return "", perr
			}
			in.Text = m.Text
		} else if len(in.Files) > 0 {
			return "", errors.New("files require app \"console\" or a web: reply address")
		}
		if perr := checkText(in.Text); perr != nil {
			return "", perr
		}
		ids, perr := s.resolve(c.Org, c.Requester, in.To)
		if perr != nil && perr.Code == "not_found" {
			return "", untaken
		} else if perr != nil {
			return "", perr
		}
		for _, id := range ids {
			if len(ids) > 1 && id == c.ReplyTo {
				continue // a group it is in itself
			}
			if app == sendAppConsole && !agentapi.IsPersonID(id) {
				target := id
				if len(ids) == 1 {
					target = in.To
				}
				refused = append(refused, fmt.Sprintf("console messages reach people in the org, not %s", target))
				continue
			}
			if err := s.maySendTo(c, id, len(in.Text)); err != nil {
				refused = append(refused, err.Error())
			} else {
				may = append(may, id)
			}
		}

	default:
		if len(in.Files) > 0 {
			return "", errors.New("files require app \"console\" or a web: reply address")
		}
		if strings.HasPrefix(in.To, webPrefix) {
			return "", fmt.Errorf("web: addresses go to console, not %s", app)
		}
		if perr := checkText(in.Text); perr != nil {
			return "", perr
		}
		s.syncOrgExtensions(c.Org)
		ext, ok := s.registry().Get(c.Org, app)
		if !ok {
			return "", fmt.Errorf("unknown or unavailable app %q", in.App)
		}
		if !slices.Contains(c.Sends, app) {
			return "", fmt.Errorf("%s was not given leave to message %s", c.Name, app)
		}
		switch {
		case ext.Owns(in.To):
			if other, owned := s.registry().Owns(c.Org, in.To); owned && other.Manifest().Name != app {
				return "", fmt.Errorf("%q is a %s address, not %s", in.To, other.Manifest().Name, app)
			}
			may = append(may, in.To)
		default:
			if other, owned := s.registry().Owns(c.Org, in.To); owned && other.Manifest().Name != app {
				return "", fmt.Errorf("%q is a %s address, not %s", in.To, other.Manifest().Name, app)
			}
			if isAgent(in.To) {
				return "", fmt.Errorf("%s is an agent; omit app to message an agent", in.To)
			}
			people, matched, perr := s.resolveOrgPeople(c.Org, c.Requester, in.To)
			if perr != nil {
				return "", perr
			}
			if matched {
				bareName := !strings.EqualFold(in.To, "me") && !agentapi.IsPersonID(in.To) && !strings.HasPrefix(in.To, groupPrefix)
				if bareName {
					channelCand := resolveAppTarget(ext, app, strings.ToLower(in.To))
					exists, err := appChannelExists(ctx, ext, c.Org, channelCand)
					if err != nil {
						return "", err
					}
					if exists {
						return "", fmt.Errorf("%q matches both an org member and a %s channel; pass %s for the channel or an explicit person target", in.To, app, channelCand)
					}
				}
				for _, id := range people {
					if len(people) > 1 && id == c.ReplyTo {
						continue
					}
					if !agentapi.IsPersonID(id) {
						refused = append(refused, fmt.Sprintf("%s is not a person on %s", id, app))
						continue
					}
					if err := s.maySendTo(c, id, len(in.Text)); err != nil {
						refused = append(refused, err.Error())
						continue
					}
					target, err := s.personAppTarget(c.Org, id, app, ext)
					if err != nil {
						refused = append(refused, err.Error())
						continue
					}
					if !slices.Contains(may, target) {
						recipients[target] = id
						may = append(may, target)
					}
				}
			} else {
				if hire, perr := s.hireNamed(c.Org, strings.ToLower(in.To)); perr != nil {
					return "", perr
				} else if hire != "" {
					channelCand := resolveAppTarget(ext, app, strings.ToLower(in.To))
					exists, err := appChannelExists(ctx, ext, c.Org, channelCand)
					if err != nil {
						return "", err
					}
					if exists {
						return "", fmt.Errorf("%q matches both hire %s and a %s channel; omit app for the hire or pass %s for the channel", in.To, in.To, app, channelCand)
					}
					return "", fmt.Errorf("%s is an agent; omit app to message an agent", in.To)
				}
				cand := resolveAppTarget(ext, app, in.To)
				if cand == "" || !ext.Owns(cand) {
					return "", fmt.Errorf("%q is not a valid %s target", in.To, app)
				}
				if other, owned := s.registry().Owns(c.Org, cand); owned && other.Manifest().Name != app {
					return "", fmt.Errorf("%q is a %s address, not %s", cand, other.Manifest().Name, app)
				}
				may = append(may, cand)
			}
		}
	}

	from := s.members(c.Org)(c.ReplyTo)
	from.Name = c.from()
	caller := sdk.NewCaller(c.Org, c.hire(), "", nil)
	caller.ReplyTo = c.ReplyTo
	// Extensions may relay this post to other hires, including when posting with the hire's own bot.
	if c.Outside {
		ctx = context.WithValue(ctx, outsidePost{}, true)
	}
	a := author{org: c.Org, Member: from, from: c.from(), replyTo: c.ReplyTo, caller: caller, recipients: recipients, via: viaTools,
		origin: func(machine string) *agentapi.Origin { return originOf(c, machine) }}
	var said []string
	for _, r := range s.sendEach(ctx, a, may, m) {
		machine, _, _ := agentapi.SplitID(r.ID)
		if agentapi.IsAgentAddress(r.ID) {
			machine = r.ID
		}
		if agentapi.IsPersonID(r.ID) {
			r.ID = s.store.nameOf(r.ID)
		}
		switch {
		case r.Error != nil && agentapi.IsAgentMachine(machine) && slices.Contains([]string{"forbidden", "not_found", "offline"}, r.Error.Code):
			refused = append(refused, untaken.Error())
		case r.Error != nil:
			refused = append(refused, r.Error.Error())
		case r.Reason != "":
			said = append(said, "Saved for "+r.ID+": "+r.Reason+".")
		case r.TS != "" && strings.HasSuffix(r.ID, "/"+r.TS):
			said = append(said, "Posted at the top of "+strings.TrimSuffix(r.ID, "/"+r.TS)+". A thread under it is "+r.ID+".")
		case app == sendAppConsole && r.Via == "website":
			said = append(said, "Delivered to "+r.ID+" in console. What it sends back comes to you as a message.")
		default:
			said = append(said, "Delivered to "+r.ID+". What it sends back comes to you as a message.")
		}
	}
	if len(said) == 0 {
		return "", errors.New(cmp.Or(strings.Join(refused, "\n"), "nobody is in "+in.To))
	}
	return strings.Join(append(said, refused...), "\n"), nil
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
	var in agentapi.PeekRequest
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
	var in agentapi.KeysRequest
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	if err := agentapi.ValidatePaneKey(in.Key); err != nil {
		return "", err
	}
	machine, session, err := paneAgent(in.ID)
	if err != nil {
		return "", err
	}
	if err := s.mayHandle(c, machine); err != nil {
		return "", err
	}
	perr := s.press(ctx, c.Org, machine, session, in.Key, startOrigin(c))
	s.logMessage(c, in.ID, "keys", perr)
	if perr != nil {
		return "", startRefused(perr, machine)
	}
	return "Sent " + in.Key + " to " + in.ID + ".", nil
}

func (s *Server) toolStartAgent(ctx context.Context, c Caller, args json.RawMessage) (string, error) {
	var in struct {
		Machine  string                 `json:"machine"`
		Harness  string                 `json:"harness"`
		Worktree *agentapi.WorktreeSpec `json:"worktree"`
		Cwd      string                 `json:"cwd"`
		Name     string                 `json:"name"`
		Prompt   string                 `json:"prompt"`
		Session  string                 `json:"session"`
		// Launcher, LauncherArgs, and Args are as agentapi.StartOptions has them: a launcher by name and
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
	case !agentapi.HasName(in.Name):
		return "", fmt.Errorf("name the agent: a short Title Case name for the task, shown as the tab's label, like \"Fix Login Redirect\"")
	case strings.TrimSpace(in.Prompt) == "":
		return "", fmt.Errorf("the prompt is empty: it is all the new agent knows")
	}
	if err := agentapi.ValidLauncher(in.Launcher, in.LauncherArgs); err != nil {
		return "", err
	}
	// The machine starts it its own way: its multiplexer, and its command unless a launcher is named. A
	// hire never writes a command line, only which of the multiplexer's sessions gets the new window, a
	// launcher by name, and words for it and the agent, which the machine holds to its owner's say
	// (local.Shared.Start).
	req := agentapi.StartRequest{Machine: in.Machine, Kind: strings.ToLower(strings.TrimSpace(in.Harness)), Dir: in.Cwd, Name: in.Name, Prompt: in.Prompt, Trust: true,
		StartOptions: agentapi.StartOptions{Worktree: in.Worktree, Session: strings.TrimSpace(in.Session), Launcher: in.Launcher, LauncherArgs: in.LauncherArgs, Args: in.Args}}
	// On a machine someone else owns, its owner approves the start first.
	restore, err := s.startApproval(c, req, p.ID)
	if err != nil {
		s.logMessage(c, in.Machine, "start", agentapi.Errorf("approval_required", "%v", err))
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
	method := agentapi.CallStop
	req := agentapi.LocalStop{RemoveWorktree: in.RemoveWorktree, Force: in.Force, Origin: startOrigin(c)}
	if p := s.hirePolicy(c, machine); p.ID != "" {
		if !c.Starts || c.onlyMessages() || p.Start == nil || !p.Start.StopOwn || in.Force || in.RemoveWorktree {
			return "", agentapi.Errorf("forbidden", "scoped stop requires owner approval for your own idle launches, without force or worktree removal")
		}
		if !s.launchedByHire(c.Org, machine, in.ID, c.ReplyTo) {
			return "", agentapi.Errorf("forbidden", "this hire did not directly launch that session")
		}
		method, req.HireScope = agentapi.CallHireStop, p.Start
	} else if err := s.mayHandle(c, machine); err != nil {
		return "", err
	}
	id, machine, session, err := s.resolveAgent(c.Org, in.ID)
	if err != nil {
		return "", err
	}
	if req.HireScope != nil && id != in.ID {
		return "", agentapi.Errorf("forbidden", "use the exact launch ID")
	}
	req.ID = session
	raw, perr := s.callFor(ctx, agentapi.StopWaitFor(nil), c.Org, machine, method, req)
	s.logMessage(c, id, "stop", perr)
	if perr != nil {
		return "", startRefused(perr, machine)
	}
	var out agentapi.StopResult
	_ = json.Unmarshal(raw, &out)
	if !out.Stopped {
		return fmt.Sprintf("Asked %s to stop (%s), but it was still running when the wait ended.", in.ID, cmp.Or(out.How, "stop")), nil
	}
	return "Stopped " + in.ID + "." + out.CleanupText(), nil
}

// ToolWait is the longest a tool may take to answer, for whoever must keep a connection open for it: a
// start.
func (s *Server) ToolWait() time.Duration { return agentapi.StartWait + time.Minute }

// splitAgent splits an agent's full ID, or takes the machine of a hire's name (agent-ops), with no
// session: resolveAgent finds the agent that has the name now.
func splitAgent(id string) (machine, session string, err error) {
	if agentapi.IsAgentAddress(id) {
		return id, "", nil
	}
	machine, session, ok := agentapi.SplitID(id)
	if !ok {
		return "", "", agentapi.Errorf("bad_request", "%q is not an agent ID like laptop/cc-1a2b3c4d or agent-ops; members gives them", id)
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
	if id = at[0]; isLasting(id) {
		return "", "", "", agentapi.Errorf("not_found", "no agent has the ID %s", id)
	}
	if _, _, err := splitAgent(id); err != nil {
		return "", "", "", err
	}
	full, perr := s.address(org, id)
	if perr != nil {
		return "", "", "", perr
	}
	machine, session, ok := agentapi.SplitID(full)
	if !ok {
		return "", "", "", agentapi.Errorf("bad_request", "%q is not an agent ID like laptop/cc-1a2b3c4d or agent-ops; members gives them", id)
	}
	return full, machine, session, nil
}

// finishStart executes a validated start_agent request on its target machine, logs it, restores any spent
// approval if the machine refused before starting, and formats the result for the requesting agent.
func (s *Server) finishStart(ctx context.Context, c Caller, req agentapi.StartRequest, generation string, restore func()) (string, error) {
	p := s.hirePolicy(c, req.Machine)
	if p.ID != generation || p.ID != "" && p.Start == nil {
		return "", fmt.Errorf("machine access changed; nothing started. Ask for a new start")
	}
	res, perr := s.startOn(ctx, c.Org, c.hire(), c.ReplyTo, c.Requester, startOrigin(c), req, p.Start)
	s.logMessage(c, req.Machine, "start", perr)
	if perr != nil {
		if refusedBeforeStart(perr) && ctx.Err() == nil {
			// The machine turned the start down before opening anything: an approval this start spent is the
			// same call's again. A start that timed out or lost its machine may have begun, and keeps it spent.
			restore()
		}
		return "", startRefused(perr, req.Machine)
	}
	var out agentapi.StartResult
	_ = json.Unmarshal(res, &out)
	stop := " Stop it with stop_agent when its work is done, which closes its window."
	if p.Start != nil && p.Start.StopOwn {
		stop = " Use stop_agent with its exact ID only when idle, without force or worktree removal."
	} else if p.Start != nil {
		stop = " Ask the machine owner to stop it when done; scoped launch access cannot close terminals."
	}
	if out.ID == "" {
		text := fmt.Sprintf("Started %s on %s%s, but it had not shown up when the wait ended (%s). members will show it once it has.", req.Kind, req.Machine, inPlace(out)+out.Description(), cmp.Or(out.Status, "starting"))
		if out.Status == agentapi.LaunchNotRegistered || out.Status == agentapi.LaunchWaitingForSetup {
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
	if bind, ok := ctx.Value(corehost.StartedAgentKey{}).(corehost.StartedAgent); ok {
		if machine, _, valid := agentapi.SplitID(out.ID); valid && machine == req.Machine {
			var joined string
			if err := s.store.db.QueryRow("SELECT joined_at FROM machines WHERE org = ? AND name = ?", c.Org, machine).Scan(&joined); err != nil {
				s.log.Warn("delegation bind failed", "org", c.Org, "agent", out.ID, "err", err)
			} else if at, err := time.Parse(time.RFC3339Nano, joined); err != nil {
				s.log.Warn("delegation bind failed", "org", c.Org, "agent", out.ID, "err", err)
			} else if err := bind(out.ID, (caller{machine: machine, joinedAt: at}).machineSource()); err != nil {
				s.log.Warn("delegation bind failed", "org", c.Org, "agent", out.ID, "err", err)
			}
		}
	}
	text := "Started " + out.ID + inPlace(out) + launchedBy(req.Kind, req.Launcher, req.LauncherArgs) + out.Description() + "."
	if out.Sent {
		text += " It has the prompt, and what it sends back comes to you as a message."
	} else {
		text += " The prompt was not delivered: send it with send."
	}
	return text + stop, nil
}

// refusedBeforeStart reports whether a failed start is one the machine refused before starting anything:
// one it was told nothing of, or turned down, as opposed to one cut off on the way, which may have begun.
func refusedBeforeStart(perr *agentapi.Error) bool {
	if perr.Pane != "" {
		return false
	}
	switch perr.Code {
	case "forbidden", "bad_request", "folder", "unsupported", "launcher_missing", "not_found":
		return true
	}
	return false
}
