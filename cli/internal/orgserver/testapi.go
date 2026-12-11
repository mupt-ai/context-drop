package orgserver

import (
	"context"
	"net/http/httptest"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/pool"
)

// Test helpers exported to sibling internal test packages (such as internal/orgserver/orgtest).

func (s *Server) Store() *Store                        { return s.store }
func (s *Server) Agents(org string) []pool.Agent       { return s.agents(org) }
func (s *Server) AgentStatus(org, agent string) string { return s.agentStatus(org, agent) }
func (s *Server) PublicMachinePhoto(org, machine string) string {
	return s.publicMachinePhoto(org, machine)
}
func (s *Server) HostMachine(ctx context.Context, org, name string, local pool.Local) (extensions.Hosting, error) {
	return s.hostMachine(ctx, org, name, local)
}

// ModSendForTest invokes handleSend directly as a mod with the given capabilities.
func (s *Server) ModSendForTest(org string, can []string, body string) *httptest.ResponseRecorder {
	grant := mods.Grant{Org: org, Mod: "standup", Can: map[string]bool{}}
	for _, c := range can {
		grant.Can[c] = true
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/"+org+"/send", strings.NewReader(body))
	s.handleSend(w, r, caller{org: org, mod: &grant})
	return w
}

// SetMachinePhotoBytes validates and stores a machine's photo for tests.
func (s *Store) SetMachinePhotoBytes(org, machine string, raw []byte) error {
	p, err := cleanPhoto(raw)
	if err != nil {
		return err
	}
	return s.SetMachinePhoto(org, machine, p)
}

// SetReceiptTimings configures receipt polling timings for tests.
func SetReceiptTimings(slow, every time.Duration) {
	readSlow = slow
	receiptEvery = every
}

// ReadSlow returns the current slow-agent receipt threshold.
func ReadSlow() time.Duration { return readSlow }

// ConnectStatePrefix is the prefix of console one-click OAuth state tokens.
const ConnectStatePrefix = connectState

// Activity event constants for assertions in extension tests.
const (
	EventConnected    = evConnected
	EventDisconnected = evDisconnected
	EventChanged      = evChanged
	EventOrgStyle     = evOrgStyle
	EventApproved     = evChangeApproved
	EventDenied       = evChangeDenied
)
