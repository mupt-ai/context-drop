package orgserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"

	"contextdrop.dev/context-drop/extensionapi"
)

// Telemetry is where a hosted server sends product events and the console's errors (see
// internal/telemetry, which servermain gives it). Nil, the default and a self-hosted server's, sends
// nothing. It is an interface so that the cdrop CLI, which links this package, never links that one.
type Telemetry interface {
	Analytics() bool
	Errors() bool
	Pseudonym(kind, id string) string
	Capture(event, distinctID, org string, props map[string]string)
	ConsoleError(raw []byte)
}

// productEvent is an activity-log event as product analytics knows it: its name there, and the one
// property it may carry with the values that property may take. Every other event, and every name,
// workspace, address, and message, stays out.
type productEvent struct {
	name, prop string
	values     []string
}

var productEvents = map[string]productEvent{
	evOrgCreated:     {"org_created", "via", []string{joinedByInit, "console", "admin", joinedByTailnet}},
	evMachineJoined:  {"machine_joined", "via", []string{joinedByInvite, joinedByApproval, joinedByInit, joinedByJoinToken, joinedByTailnet}},
	evMachineLeft:    {"machine_left", "", nil},
	evMachineRemoved: {"machine_removed", "", nil},
	evInviteCreated:  {"invite_created", "kind", []string{"person", "machine"}},
	evPersonJoined:   {"person_joined", "via", []string{joinedByInvite, joinedByTailnet}},
	evPersonLeft:     {"person_left", "", nil},
	evPersonRemoved:  {"person_removed", "", nil},
	evRoleChanged:    {"role_changed", "role", []string{"owner", "member"}},
	evSignIn:         {"console_signed_in", "provider", []string{"github", "google", tailscaleLogin, "machine"}},
	// An extension is named only when it is one built into the server, never one an org added.
	evConnected:    {"extension_connected", "extension", nil},
	evDisconnected: {"extension_disconnected", "extension", nil},
	evModDeployed:  {"mod_deployed", "", nil},
	evModRemoved:   {"mod_removed", "", nil},
}

// consoleViews are the console's screens, as app.js names them: its pages, and the one-off screens of
// someone signed in.
var consoleViews = []string{"agents", "hires", "messages", "machines", "people", "connections", "credentials", "activity", "mods",
	"org-settings", "billing", "settings", "create", "join", "device", "approve", "message"}

// Each address may send the console's views and errors this often an hour.
const (
	viewsPerHour  = 600
	errorsPerHour = 30
)

// track sends an activity-log event to product analytics, when it is one of productEvents. The org is
// named by its pseudonym and the event makes no person.
func (s *Server) track(r *http.Request, org string, e Event) {
	pe, ok := productEvents[e.Event]
	if s.Telemetry == nil || !s.Telemetry.Analytics() || !ok || (r != nil && optedOut(r)) {
		return
	}
	value := e.Detail
	switch e.Event {
	case evSignIn:
		if value == "" {
			value = "machine"
		}
	case evConnected, evDisconnected:
		value = ""
		for _, x := range s.Extensions {
			if x.Name() == e.Target {
				value = e.Target
			}
		}
	}
	props := map[string]string{}
	if pe.prop != "" && value != "" && (pe.values == nil || slices.Contains(pe.values, value)) {
		props[pe.prop] = value
	}
	s.Telemetry.Capture(pe.name, "", s.Telemetry.Pseudonym("org", org), props)
}

// optedOut reports whether the browser asked not to be tracked.
func optedOut(r *http.Request) bool {
	return r.Header.Get("Sec-GPC") == "1" || r.Header.Get("DNT") == "1"
}

// webTelemetry tells the console what it may send to /api/telemetry.
type webTelemetry struct {
	SignupEmail bool `json:"signupEmail,omitempty"`
	Views       bool `json:"views"`
	Errors      bool `json:"errors"`
}

func (s *Server) webTelemetry(r *http.Request) *webTelemetry {
	if s.Telemetry == nil || (!s.Telemetry.Analytics() && !s.Telemetry.Errors()) {
		return nil
	}
	return &webTelemetry{SignupEmail: s.SignupEmail && !optedOut(r), Views: s.Telemetry.Analytics(), Errors: s.Telemetry.Errors()}
}

// handleWebTelemetry takes the console's screen changes and its scripts' errors, from someone signed
// in. It always answers 204, sent or not, so the page has nothing to wait on or retry.
func (s *Server) handleWebTelemetry(w http.ResponseWriter, r *http.Request, c webCaller) {
	defer w.WriteHeader(http.StatusNoContent)
	if s.Telemetry == nil {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	var in struct {
		View  string          `json:"view"`
		Org   string          `json:"org"` // the org on screen, for a person
		Error json.RawMessage `json:"error"`
	}
	if err != nil || json.Unmarshal(body, &in) != nil {
		return
	}
	var who, org string
	switch {
	case c.user != nil:
		who = s.Telemetry.Pseudonym("person", c.user.ID)
		if in.Org != "" && s.store.Role(in.Org, c.user.ID) != "" {
			org = s.Telemetry.Pseudonym("org", in.Org)
		}
	case c.machine != "":
		who, org = s.Telemetry.Pseudonym("machine", c.org+"/"+c.machine), s.Telemetry.Pseudonym("org", c.org)
	default:
		return // nobody signed in: there is no one to count, and nothing to trust
	}
	ip := s.client(r)
	if len(in.Error) > 0 && s.Telemetry.Errors() && s.telemetry.allow("error:"+ip, errorsPerHour) {
		s.Telemetry.ConsoleError(in.Error)
	}
	if in.View != "" && slices.Contains(consoleViews, in.View) && s.Telemetry.Analytics() && !optedOut(r) &&
		s.telemetry.allow("view:"+ip, viewsPerHour) {
		s.Telemetry.Capture("console_viewed", who, org, map[string]string{"view": in.View})
	}
}

// message_sent counts the messages that cross an org: one event for each message that reached at least
// one recipient, whoever sent it and however. Its properties say who sent it and to whom, how, and to how
// many; never what it said, nor the names of anyone at either end. A person who sent it is named by the
// same pseudonym their console views are, so a day's senders can be told apart and counted; anyone
// else's message is the org's alone and makes no person in PostHog.
const evMessageSent = "message_sent"

// Who is at either end of a message. A message is a person's only when the server knows who they are in
// the org, from how they signed in or linked their account, never from what the message or its sender
// says: a message from someone it can't place is unknown's, and is never counted as a person's.
const (
	partyHuman   = "human"
	partyAgent   = "agent"
	partyMod     = "mod"
	partyUnknown = "unknown"
)

// How a message was sent, besides the extensions built into the server, which are named as themselves.
const (
	viaCdrop     = "cdrop"     // an agent's or a machine's send through the server
	viaLocal     = "local"     // between two agents on one machine, which reported it
	viaTools     = "tools"     // a hire's, or a personal agent's, through the org's tools
	viaExtension = "extension" // an extension an org added
)

// sentMessage is one message that was sent.
type sentMessage struct {
	org string
	// from is one of the parties, and person, when from is partyHuman, who they are.
	from, person string
	// to is partyAgent or partyHuman.
	to string
	// via is how it was sent; reached how many it reached.
	via     string
	reached int
}

// untrackedKey marks a request whose browser asked not to be tracked (see untracked).
type untrackedKey struct{}

// untracked carries a browser's request not to be tracked into r's context, so that nothing it leads to
// is counted, such as a message an extension hands an agent for it.
func untracked(r *http.Request) *http.Request {
	if !optedOut(r) {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), untrackedKey{}, true))
}

// sentBy is who sent what a caller sent for agent, as message_sent counts senders: a mod, an agent, or a
// machine that named no agent, which could be a person at a terminal or a script, and so is unknown.
func (c caller) sentBy(agent string) string {
	switch {
	case c.mod != nil:
		return partyMod
	case agent != "":
		return partyAgent
	}
	return partyUnknown
}

// via names an extension as message_sent may: by its name when it is built into the server, and only
// as an extension when an org added it.
func (s *Server) via(ext string) string {
	for _, x := range s.Extensions {
		if x.Name() == ext {
			return ext
		}
	}
	return viaExtension
}

// trackSent counts a message that was sent, once: not when it reached nobody, when ctx is a request whose
// browser asked not to be tracked, when it repeats a message already sent (extensionapi.WithRelay), or
// when the message the extension named in ctx (extensionapi.WithMessage) was counted already, as when it
// is handed to several agents or heard by several of an org's apps.
func (s *Server) trackSent(ctx context.Context, m sentMessage) {
	if s.Telemetry == nil || !s.Telemetry.Analytics() || m.reached < 1 || ctx.Value(untrackedKey{}) != nil || extensionapi.Relayed(ctx) {
		return
	}
	if m.from != partyHuman || m.person == "" || s.store.Role(m.org, m.person) == "" {
		if m.from == partyHuman {
			m.from = partyUnknown
		}
		m.person = ""
	}
	if id := extensionapi.MessageOf(ctx); id != "" && !s.store.Once(evMessageSent, hash(m.org+"\x00"+m.via+"\x00"+id)) {
		return
	}
	reached := "1"
	switch {
	case m.reached > 5:
		reached = "6+"
	case m.reached > 1:
		reached = "2-5"
	}
	who := ""
	if m.from == partyHuman {
		who = s.Telemetry.Pseudonym("person", m.person)
	}
	s.Telemetry.Capture(evMessageSent, who, s.Telemetry.Pseudonym("org", m.org), map[string]string{
		"direction":  m.from + "_to_" + m.to,
		"sender":     m.from,
		"recipient":  m.to,
		"via":        m.via,
		"recipients": reached,
	})
}
