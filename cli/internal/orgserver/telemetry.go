package orgserver

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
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
var consoleViews = []string{"agents", "persistent", "messages", "machines", "people", "connections", "activity", "mods",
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
	Views  bool `json:"views"`
	Errors bool `json:"errors"`
}

func (s *Server) webTelemetry() *webTelemetry {
	if s.Telemetry == nil || (!s.Telemetry.Analytics() && !s.Telemetry.Errors()) {
		return nil
	}
	return &webTelemetry{Views: s.Telemetry.Analytics(), Errors: s.Telemetry.Errors()}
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
