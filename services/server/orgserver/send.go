package orgserver

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/services/server/corehost"
)

// Every message a member, a machine, or a mod sends goes through here, whatever it was sent with, so what its
// recipient is told of who sent it, and what is kept of it, is decided once. A message to an agent is handed to
// the machine that runs it, which may refuse. One to a person is kept for them to read, and they are notified
// where they said (links.go). One to a place, such as a channel, goes to the extension that knows it.

// author is who sends a message, as the server knows them from the credential it came with.
type author struct {
	org string
	Member
	// from is what the agents and people it reaches are told the author is called.
	from string
	// human is set for a person's own words, and for nothing sent on their behalf.
	human bool
	// replyTo is what an answer is sent to: an agent's ID or a person's handle. Empty for a machine or a mod.
	replyTo     string
	reportRoute string // opaque return route for a delegated report
	// only is the one hire an app's key reaches, by its full ID; empty for any other author.
	only string
	// caller is the author as an extension that carries the message, or limits who may send one, sees them.
	caller sdk.Caller
	// recipients maps each app address in a send (possibly to a group) to its intended org person.
	recipients map[string]string
	// origin is what the machine that runs an agent is told of them, to take the message or refuse it.
	origin func(machine string) *agentapi.Origin
	// request is the one that asked, for the activity log; nil for a hire's tool.
	request *http.Request
	// via is what message_sent counts a message to a member as sent with.
	via string
}

// author is who a machine's or a mod's request sends as: the agent it says it is from (its session), or else
// the machine or the mod itself, with the label it gave. It is never a person: an agent runs cdrop with the
// same credential its person does.
func (s *Server) author(r *http.Request, c caller, label, agent string) author {
	a := author{org: c.org, from: c.sender(label), caller: c.ext(), request: r, via: viaCdrop,
		origin: func(string) *agentapi.Origin { return &agentapi.Origin{} }}
	if c.mod != nil {
		a.Member = Member{ID: a.from, Name: a.from, Kind: kindMod}
		return a
	}
	if a.replyTo = c.session(agent); a.replyTo != "" {
		a.Member = s.members(c.org)(a.replyTo)
	} else {
		a.Member = Member{ID: c.machine, Name: a.from, Kind: kindMachine}
	}
	a.origin = func(machine string) *agentapi.Origin {
		o := &agentapi.Origin{Machine: c.machine, SameOwner: s.store.SameOwner(c.org, c.machine, machine)}
		if agentapi.IsAgentMachine(machine) {
			// A hire binds the person behind the sending agent to the turn the message starts.
			o.Requester, o.StarterRecorded = s.starterOf(c.org, c.machine, a.replyTo)
			o.Sender = c.machineSource()
		}
		return o
	}
	return a
}

// personAuthor is a person sending their own words, as the server knows by how they signed in. A hire works on
// the message as theirs.
func (s *Server) personAuthor(r *http.Request, org, userID string) (author, error) {
	name, since, ok, err := (host{s: s}).Member(org, userID)
	if err != nil {
		return author{}, err
	}
	if !ok {
		return author{}, &refusedError{"you are not in org " + org}
	}
	people, err := s.store.People(org)
	if err != nil {
		return author{}, err
	}
	handles, err := s.handles(org, people)
	if err != nil {
		return author{}, err
	}
	return author{org: org, Member: Member{ID: userID, Name: name, Kind: kindPerson}, from: name, human: true, replyTo: handles[userID],
		caller: sdk.NewCaller(org, "", "", nil), request: r, via: viaCdrop, origin: func(machine string) *agentapi.Origin {
			o := &agentapi.Origin{Person: name, Owner: userID, SameOwner: s.store.Owns(org, userID, machine), Human: true}
			if agentapi.IsAgentMachine(machine) {
				o.Requester, o.MemberSince = userID, since
			}
			return o
		}}, nil
}

// threadShape is what an app may call a conversation.
var threadShape = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// checkText refuses a message with nothing in it, or too much.
func checkText(text string) *agentapi.Error {
	switch {
	case strings.TrimSpace(text) == "":
		return agentapi.Errorf("bad_request", "message is empty")
	case len(text) > maxAPIText || !utf8.ValidString(text):
		return agentapi.Errorf("bad_request", "a message is at most %d KB of text", maxAPIText>>10)
	}
	return nil
}

// sendTo sends m to whoever a word someone typed names (see resolve), or, when it answers a message (m.ReplyTo),
// to whoever sent that one to a. One member of a group that cannot be sent to does not
// stop the others: each has a result. once, when set, makes the same message safe to send again: it says
// which one it is to the credential it came with. An app's key sends to its hire alone, whatever it names.
func (s *Server) sendTo(ctx context.Context, a author, typed string, m Message, once string) (sent agentapi.SendResponse, perr *agentapi.Error) {
	if perr := checkText(m.Text); perr != nil {
		return sent, perr
	}
	if m.Thread != "" && (a.only == "" || !threadShape.MatchString(m.Thread)) {
		return sent, agentapi.Errorf("bad_request", "thread is an app's name for a conversation with a hire, sent with a key to that hire: up to 128 letters, digits, and . _ : -")
	}
	if m.ReplyTo != "" {
		if typed+m.Thread != "" {
			return sent, agentapi.Errorf("bad_request", "an answer goes to whoever sent the message, where they sent it: leave out who it is for")
		}
		if s.store.db.QueryRow(`SELECT sender, thread FROM messages WHERE org = ? AND id = ? AND recipient = ? AND sender <> ''`, a.org, m.ReplyTo, a.ID).Scan(&typed, &m.Thread) != nil ||
			!agentapi.IsPersonID(typed) && !isAgent(typed) {
			return sent, agentapi.Errorf("not_found", "nobody to answer: no member sent you a message %s", m.ReplyTo)
		}
	}
	ids, perr := s.resolve(a.org, s.personOf(a), cmp.Or(typed, a.only))
	if a.only != "" {
		if perr != nil || len(ids) != 1 || s.fullID(a.org, ids[0]) != a.only {
			return sent, agentapi.Errorf("forbidden", "this key messages one hire, and nobody else")
		}
	}
	// Refused before it is told that nobody goes by the name, which is what a mod with no send may not learn.
	if refused := s.maySend(a, ids); refused != nil {
		return sent, refused
	}
	if perr != nil {
		return sent, perr
	}
	contentHash := ""
	if m.web && m.ClientID != "" {
		if len(ids) != 1 || ids[0] != typed || (!agentapi.IsPersonID(typed) && !isAgent(typed)) {
			return sent, agentapi.Errorf("bad_request", "choose one member by ID")
		}
		once = webOnce(a.ID, m.ClientID)
		contentHash = webSendHash(m)
	} else if once != "" {
		contentHash = hash(m.Thread + "\x00" + m.Text)
	}
	if once != "" {
		if len(ids) == 1 {
			ids[0] = s.fullID(a.org, ids[0]) // the message is one to the agent, however it was named
		}
		once = hash(a.org + "\x00" + once + "\x00" + strings.Join(ids, " "))
		if send, message, perr := s.claimOnceHash(once, a.org, contentHash); perr != nil {
			return sent, perr
		} else if !send {
			for _, id := range ids {
				sent.Results = append(sent.Results, agentapi.SendResult{ID: id, Message: message, Delivered: !agentapi.IsPersonID(id)})
			}
			sent.Duplicate = true
			return sent, nil
		}
	}
	// A replay returns above, even if a newer handoff is in progress.
	if m.web && m.ClientID != "" {
		if err := s.store.orderWebSend(ctx, a.org, a.ID, ids[0], m); err != nil {
			s.settleOnce(once, nil, err) // no delivery was attempted
			return sent, err
		}
	}
	sent.Results = s.sendEach(ctx, a, ids, m)
	if len(sent.Results) == 0 {
		perr = agentapi.Errorf("not_found", "nobody is in %s", typed)
	}
	// It may be sent again only when it is known to have reached nobody: not when one of them never answered.
	for _, r := range sent.Results {
		if perr = r.Error; perr == nil || perr.Code == "timeout" {
			break
		}
	}
	s.settleOnce(once, sent.Results, perr)
	if m.web && m.ClientID != "" && (perr == nil || perr.Code == "timeout") {
		s.store.finishWebSend(once, perr != nil)
	}
	if len(sent.Results) > 1 {
		return sent, nil // each result says how it went
	}
	return sent, perr
}

// fullID is the full ID of the agent id names, or id when it names none.
func (s *Server) fullID(org, id string) string {
	if isAgent(id) {
		if full, _, _, err := s.resolveAgent(org, id); err == nil {
			return full
		}
	}
	return id
}

// personOf is the person an author is or acts for: who "me" is to them.
func (s *Server) personOf(a author) string {
	if a.Kind == kindPerson {
		return a.ID
	}
	who, _ := s.starterOf(a.org, a.caller.Machine, a.replyTo)
	return who
}

// maySend refuses a mod that lacks the capability its recipients take: send for the org's members, and for a
// place its extension's own.
func (s *Server) maySend(a author, ids []string) *agentapi.Error {
	need := "send"
	if len(ids) == 1 && !agentapi.IsPersonID(ids[0]) && !isAgent(ids[0]) {
		if ext, ok := s.registry().Owns(a.org, ids[0]); ok {
			need = ext.Manifest().Name
		}
	}
	if !a.caller.May(need) {
		return agentapi.Errorf("forbidden", "mod %s needs %q in its can list", a.caller.Mod, need)
	}
	return nil
}

// sendEach sends m to each of ids at once, but never to its author, and keeps what is to be kept of it.
func (s *Server) sendEach(ctx context.Context, a author, ids []string, m Message) []agentapi.SendResult {
	m.Kind, m.From, m.Human = kindSend, a.Member, a.human
	if len(ids) > 1 {
		ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == a.ID })
	}
	if len(ids) > 1 {
		m.Batch, m.BatchSize = newID(), len(ids)
	}
	results := make([]agentapi.SendResult, len(ids))
	var wg sync.WaitGroup
	describe := s.members(a.org) // a subagent may end while its message is delivered
	for i, id := range ids {
		wg.Go(func() { results[i] = s.sendOne(ctx, a, id, m, describe) })
	}
	wg.Wait()
	type sent struct{ to, via string }
	reached := map[sent]int{}
	for i, id := range ids {
		switch {
		case results[i].Error != nil:
		case isAgent(id):
			reached[sent{partyAgent, a.via}]++
		case agentapi.IsPersonID(id):
			reached[sent{partyHuman, a.via}]++
		default:
			reached[sent{partyHuman, s.via(results[i].Via)}]++
		}
	}
	for to, n := range reached {
		s.trackSent(ctx, sentMessage{org: a.org, from: a.party(), person: a.ID, to: to.to, via: to.via, reached: n})
	}
	return results
}

// sendOne sends m to one member or place, and says how it went.
func (s *Server) sendOne(ctx context.Context, a author, id string, m Message, describe func(string) Member) agentapi.SendResult {
	var res agentapi.SendResult
	switch {
	case id == a.ID:
		return agentapi.SendResult{ID: id, Error: agentapi.Errorf("bad_request", "that is you")}
	case agentapi.IsPersonID(id):
		if s.store.Role(a.org, id) == "" {
			return agentapi.SendResult{ID: id, Error: agentapi.Errorf("not_found", "they are no longer in %s", a.org)}
		}
		m.To = describe(id)
		res = s.sendToPerson(ctx, a, m)
	case isAgent(id):
		full, machine, session, err := s.resolveAgent(a.org, id)
		if err != nil {
			return agentapi.SendResult{ID: id, Error: agentapi.AsError(err)}
		}
		if full == a.ID {
			return agentapi.SendResult{ID: full, Error: agentapi.Errorf("bad_request", "that is you")}
		}
		m.To, id = describe(full), full
		origin := a.origin(machine)
		origin.ReportRoute = a.reportRoute
		if a.human && agentapi.IsAgentMachine(machine) {
			source := "web"
			if origin.APIKey != "" {
				source = "api"
			}
			// Use the hire's delivery ID here. The inbox cursor is assigned only when kept.
			origin.Message = &sdk.MessageDetails{Source: source, Sender: a.ID, Channel: conversationID(a.ID, full), Thread: cmp.Or(m.Thread, m.ReplyTo), Reply: m.ReplyTo != "", ReplyTo: a.replyTo}
		}
		if a.only != "" {
			// The hire answers the message by its ID, which it has whether or not the message is kept.
			m.ID = messageID(time.Now())
			origin.App = &agentapi.App{Thread: m.Thread, Message: m.ID}
		}
		in := agentapi.LocalSend{ID: session, Text: m.Text, From: a.from, ReplyTo: a.replyTo, Origin: origin, AsPerson: a.human, ReportDelivery: a.human}
		if reply, ok := ctx.Value(corehost.AgentReplyKey{}).(corehost.AgentReply); ok && !agentapi.IsAgentMachine(machine) {
			source, _ := s.store.machineSourceFor(a.org, machine)
			var requester string
			if source != "" {
				requester, _ = s.starterOf(a.org, machine, full)
			}
			route, err := reply(full, source, requester)
			if err != nil {
				return agentapi.SendResult{ID: full, Error: agentapi.AsError(err)}
			}
			if route != "" {
				in.ReplyTo = "report:" + a.replyTo + ":" + route
			}
		}
		codingWeb := m.web && !agentapi.IsAgentMachine(machine)
		wasWorking := false
		if m.web {
			if !s.keepsMessages() {
				return agentapi.SendResult{ID: id, Error: agentapi.Errorf("unsupported", "web chat requires message retention")}
			}
			if codingWeb {
				live := false
				for _, agent := range s.agents(a.org) {
					if agent.ID == full && agent.Role == agentapi.RoleMain && agent.Status != agentapi.StatusOffline {
						live = true
						wasWorking = agent.Status == agentapi.StatusWorking
						break
					}
				}
				if !live {
					return agentapi.SendResult{ID: id, Error: agentapi.Errorf("offline", "this agent is no longer available")}
				}
				if perr := s.machineAcceptsPerson(a.org, machine, a.ID); perr != nil {
					return agentapi.SendResult{ID: id, Error: perr}
				}
				for _, f := range m.uploads {
					if f.Type != "text/plain" {
						return agentapi.SendResult{ID: id, Error: agentapi.Errorf("unsupported", "coding sessions accept text attachments only")}
					}
					in.Text += "\n\n[Attachment " + f.Name + "]\n" + string(f.Data)
				}
				if perr := checkText(in.Text); perr != nil {
					return agentapi.SendResult{ID: id, Error: perr}
				}
			} else if g, ok := s.keeper().(interface{ ConsoleEnabled(org, agent string) bool }); ok && !g.ConsoleEnabled(a.org, full) {
				return agentapi.SendResult{ID: id, Error: agentapi.Errorf("forbidden", "console messaging is disabled for this hire")}
			}
			// Persist before delivery so even a synchronous reply can be addressed.
			m.Receipt = receiptSending
			m.ID, err = s.keepMessage(a.org, m)
			if err != nil {
				return agentapi.SendResult{ID: id, Error: agentapi.Errorf("failed", "could not save your message")}
			}
			m.deliverWeb(&in)
			if codingWeb {
				// The daemon selects direct input from the verified website origin.
				// AsPerson alone would allow older daemons to fall back to peer delivery.
				in.AsPerson = false
				in.Attachments = nil
			}
		}
		res = s.handOver(ctx, a.org, machine, in)
		res.ID = full
		res.DeliveryMethod, res.FallbackReason = knownDelivery(res, origin.SameOwner)
		res.Message = cmp.Or(s.keepSent(a.org, m, in.Text, res, "", sdk.Watch{}), m.ID)
		if codingWeb && res.Error == nil && res.Delivered && !wasWorking {
			s.store.SetWebTyping(a.org, full, conversationID(a.ID, full), a.ID, res.Message, false)
		}
	default:
		if len(m.uploads) > 0 {
			return agentapi.SendResult{ID: id, Error: agentapi.Errorf("unsupported", "files require a web conversation")}
		}
		ext, ok := s.registry().Owns(a.org, id)
		if !ok {
			return agentapi.SendResult{ID: id, Error: agentapi.Errorf("unsupported", "no extension on this server sends to %q", id)}
		}
		var perr *agentapi.Error
		a.caller.Recipient = a.recipients[id]
		res, perr = ext.Send(ctx, a.caller, id, m.Text, s.shownAs(a), a.agent())
		res.Error = perr
	}
	s.recordMessage(a.request, a.org, a.logged(), id, "send", res.Error)
	return res
}

// logged is what the activity log calls the author.
func (a author) logged() string {
	if a.human || a.only != "" {
		return a.Name
	}
	return a.ID
}

// machineAcceptsPerson checks the server's recorded accept policy for a machine before persisting a web DM.
// The machine daemon itself remains the authoritative check on delivery.
func (s *Server) machineAcceptsPerson(org, machine, userID string) *agentapi.Error {
	switch s.store.AcceptOf(org, machine) {
	case agentapi.AcceptNone:
		return agentapi.Errorf("forbidden", "%s does not accept messages; the org can only read its agents", machine)
	case agentapi.AcceptMine:
		if !s.store.Owns(org, userID, machine) {
			return agentapi.Errorf("forbidden", "%s only accepts messages from the person who added it and their machines", machine)
		}
	}
	return nil
}

// handOver hands an agent's machine a message for it. A machine that takes one and says something unreadable
// about how has taken it all the same.
func (s *Server) handOver(ctx context.Context, org, machine string, in agentapi.LocalSend) (res agentapi.SendResult) {
	raw, perr := s.call(ctx, org, machine, "send", in)
	if perr == nil && json.Unmarshal(raw, &res) != nil {
		res = agentapi.SendResult{Delivered: true}
	}
	res.Error = perr
	return res
}

// agent is the author's ID when it is an agent, which an extension routes answers back to; else "".
func (a author) agent() string {
	if a.human {
		return ""
	}
	return a.replyTo
}

// party is what message_sent counts the author as.
func (a author) party() string {
	switch {
	case a.human:
		return partyHuman
	case a.Kind == kindMod:
		return partyMod
	case a.replyTo != "":
		return partyAgent
	}
	return partyUnknown
}

// shownAs is the name a message for people is posted under: an agent goes by its session's.
func (s *Server) shownAs(a author) string {
	if agent := a.agent(); agent != "" {
		return s.agentName(a.org, agent)
	}
	return a.from
}
