package orgserver

import (
	"errors"
	"fmt"
	"net/http"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/services/server/mcpremote"
)

// mcpError answers with what went wrong adding or changing an MCP server.
func mcpError(w http.ResponseWriter, err error) {
	var perr *agentapi.Error
	if errors.As(err, &perr) {
		status := sdk.StatusFor(perr)
		if perr.Code == needsKey || perr.Code == needsName {
			status = http.StatusBadRequest
		}
		writeError(w, status, perr.Code, perr.Message)
		return
	}
	writeError(w, http.StatusBadGateway, "failed", err.Error())
}

// addMCP adds the MCP server at in.URL for a machine, once an owner approves. manifestErr is why the URL
// is not an extension's, when that was tried first.
func (s *Server) addMCP(w http.ResponseWriter, r *http.Request, c caller, in mcpAdd, manifestErr error) {
	n, err := s.tryMCP(r.Context(), c.org, c.machine, in)
	if err != nil {
		if manifestErr != nil && errors.Is(err, errNotMCP) {
			err = agentapi.Errorf("bad_request", "nothing at %s answers as an extension or an MCP server: %s; %s", in.URL, manifestErr, err)
		}
		mcpError(w, err)
		return
	}
	subject := fmt.Sprintf("%s, the MCP server at %s", n.row.Name, n.row.URL)
	if n.row.Machines {
		subject += ", for the org's machines too"
	}
	if !s.approved(w, r, c.org, c.machine, change{action: actExtensionAdd, subject: subject, binding: hash(n.row.Name + "\n" + in.URL + "\n" + in.Header + "\n" + in.ClientID)}) {
		return
	}
	out, err := s.putMCP(r, n)
	if err != nil {
		mcpError(w, err)
		return
	}
	s.record(r, c.org, Event{Event: evConnected, Actor: c.machine, Target: out.Title, Detail: in.URL})
	writeJSON(w, http.StatusOK, out)
}

// mcpNamed finds the MCP server a request of a machine's names, and answers it when there is none.
func (s *Server) mcpNamed(w http.ResponseWriter, org, name string) (*mcpBinding, bool) {
	s.syncOrgExtensions(org)
	b, ok := s.registry().Server(org, name)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("org %s has no MCP server named %q", org, name))
		return nil, false
	}
	return b.(*mcpBinding), true
}

// handleMCPRefresh lists a server's tools again: POST /v1/{org}/extensions/refresh.
func (s *Server) handleMCPRefresh(w http.ResponseWriter, r *http.Request, c caller) {
	var in struct {
		Name string `json:"name"`
	}
	if !machinesOnly(w, c) || !decode(w, r, &in) {
		return
	}
	if _, ok := s.mcpNamed(w, c.org, in.Name); ok {
		s.refreshMCP(w, r, c.org, in.Name)
	}
}

func (s *Server) refreshMCP(w http.ResponseWriter, r *http.Request, org, name string) {
	if err := s.relistMCP(r.Context(), org, name); err != nil {
		mcpError(w, err)
		return
	}
	if b, ok := s.mcpNamed(w, org, name); ok {
		writeJSON(w, http.StatusOK, s.added(r, b))
	}
}

// handleMCPEdit opens a server's tools to the org's machines, or closes them: POST /v1/{org}/extensions/edit.
func (s *Server) handleMCPEdit(w http.ResponseWriter, r *http.Request, c caller) {
	var in struct {
		Name     string `json:"name"`
		Machines *bool  `json:"machines"`
	}
	if !machinesOnly(w, c) || !decode(w, r, &in) {
		return
	}
	if in.Machines == nil {
		writeError(w, http.StatusBadRequest, "bad_request", "nothing to change; give --machines or --machines=false")
		return
	}
	b, ok := s.mcpNamed(w, c.org, in.Name)
	if !ok {
		return
	}
	if !s.approved(w, r, c.org, c.machine, change{action: actExtensionEdit, subject: b.row.Name + ": " + machinesPhrase(*in.Machines)}) {
		return
	}
	s.editMCP(w, r, c.org, c.machine, b, *in.Machines)
}

func machinesPhrase(on bool) string {
	if on {
		return "let the org's machines call its tools"
	}
	return "stop the org's machines calling its tools"
}

func (s *Server) editMCP(w http.ResponseWriter, r *http.Request, org, by string, b *mcpBinding, machines bool) {
	if err := s.changeMCP(r.Context(), org, b.row.Name, func(m *mcpRow, _ *mcpAuth) (*[]mcpremote.Tool, error) {
		m.Machines = machines
		return nil, nil
	}); err != nil {
		storeError(w, err)
		return
	}
	s.record(r, org, Event{Event: evChanged, Actor: by, Target: "connection " + b.row.Title, Detail: machinesPhrase(machines)})
	if b, ok := s.mcpNamed(w, org, b.row.Name); ok {
		writeJSON(w, http.StatusOK, s.added(r, b))
	}
}

func (s *Server) registerMCPWeb(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/connections", s.webAPI(person, s.handleWebMCPAdd))
	mux.HandleFunc("POST /api/connections/{name}/refresh", s.webAPI(person, s.handleWebMCPRefresh))
	mux.HandleFunc("PUT /api/connections/{name}/machines", s.webAPI(person, s.handleWebMCPMachines))
}

// handleWebMCPAdd adds the MCP server at the URL an owner gave in the console.
func (s *Server) handleWebMCPAdd(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, ok := s.owner(w, r, c, "adds a connection")
	var in mcpAdd
	if !ok || !decode(w, r, &in) {
		return
	}
	n, err := s.tryMCP(r.Context(), org, c.user.Name, in)
	if err != nil {
		mcpError(w, err)
		return
	}
	out, err := s.putMCP(r, n)
	if err != nil {
		mcpError(w, err)
		return
	}
	s.record(r, org, Event{Event: evConnected, Actor: c.user.Name, Target: out.Title, Detail: n.row.URL})
	writeJSON(w, http.StatusOK, out)
}

// webMCP finds the MCP server an owner's request in the console is about.
func (s *Server) webMCP(w http.ResponseWriter, r *http.Request, c webCaller) (string, *mcpBinding, bool) {
	org, ok := s.owner(w, r, c, "changes a connection")
	if !ok {
		return "", nil, false
	}
	s.syncOrgExtensions(org)
	b, _, _ := s.connection(org, r.PathValue("name"))
	m, ok := b.(*mcpBinding)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "this org has no MCP server named "+r.PathValue("name"))
	}
	return org, m, ok
}

func (s *Server) handleWebMCPRefresh(w http.ResponseWriter, r *http.Request, c webCaller) {
	if org, b, ok := s.webMCP(w, r, c); ok {
		s.refreshMCP(w, r, org, b.row.Name)
	}
}

func (s *Server) handleWebMCPMachines(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, b, ok := s.webMCP(w, r, c)
	var in struct {
		Machines bool `json:"machines"`
	}
	if ok && decode(w, r, &in) {
		s.editMCP(w, r, org, c.user.Name, b, in.Machines)
	}
}
