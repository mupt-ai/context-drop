package orgserver

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// CloudProviders is internal to the hosted hire runtime. Only in-process
// providers can receive agent prompts, never a remote manifest with the same name.
func (h host) CloudProviders(org string) map[string]extensionapi.CloudProvider {
	out := map[string]extensionapi.CloudProvider{}
	for _, b := range h.s.registry().All(org) {
		if p, ok := b.InProcess().(extensionapi.CloudProvider); ok {
			out[b.Manifest().Name] = p
		}
	}
	return out
}

// A joined machine acts as its current member. No mod, anonymous device or
// hosted worker token may use the CLI endpoints to bypass tool permissions.
func (s *Server) cloudScope(c caller) (extensionapi.CloudScope, bool) {
	if c.mod != nil || c.host != "" || pool.IsAgentMachine(c.machine) {
		return extensionapi.CloudScope{}, false
	}
	user := s.store.Owner(c.org, c.machine)
	_, since, member, err := (host{s: s}).Member(c.org, user)
	if user == "" || err != nil || !member {
		return extensionapi.CloudScope{}, false
	}
	return extensionapi.CloudScope{Org: c.org, Actor: "member:" + user + ":" + since}, true
}

func cloudAgent(kind string, a extensionapi.CloudAgent) pool.Agent {
	place := pool.CloudPrefix + kind
	return pool.Agent{ID: place + "/" + a.ID, Machine: place, Kind: kind, Role: pool.RoleMain, Status: a.Status, Name: a.Name, LastActive: a.Updated.Format(time.RFC3339Nano), LocationLabel: kind + " cloud"}
}

func (s *Server) withCloud(ctx context.Context, c caller, rows []pool.Agent) []pool.Agent {
	providers := (host{s: s}).CloudProviders(c.org)
	if len(providers) == 0 {
		return rows
	}
	scope, ok := s.cloudScope(c)
	if !ok {
		return rows
	}
	for kind, p := range providers {
		list, err := p.ListCloud(ctx, scope)
		if err == nil {
			for _, a := range list {
				rows = append(rows, cloudAgent(kind, a))
			}
		}
	}
	return rows
}

type cloudOp func(extensionapi.CloudProvider, extensionapi.CloudScope, string) (any, error)

func (s *Server) cloudCall(w http.ResponseWriter, c caller, kind, id string, op cloudOp) {
	a, ok := s.cloudScope(c)
	if !ok {
		writeError(w, 403, "forbidden", "cloud agents require a member's machine")
		return
	}
	p := (host{s: s}).CloudProviders(c.org)[kind]
	if p == nil {
		writeError(w, 404, "not_found", "no such cloud provider")
		return
	}
	out, err := op(p, a, id)
	if errors.Is(err, extensionapi.ErrCloudNotFound) {
		writeError(w, 404, "not_found", err.Error())
		return
	}
	if err != nil {
		writeError(w, 422, "cloud", err.Error())
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) cloudTarget(w http.ResponseWriter, c caller, id string, op cloudOp) bool {
	kind, session, ok := pool.SplitCloudID(id)
	if ok {
		s.cloudCall(w, c, kind, session, op)
	}
	return ok
}

func (s *Server) startCloud(w http.ResponseWriter, r *http.Request, c caller, in pool.StartRequest) {
	if in.Machine != pool.CloudPrefix+in.Kind || !agents.Named(in.Name) || strings.TrimSpace(in.Prompt) == "" || len(in.StartOptions.Names()) > 0 || in.Dir != "" || in.Trust {
		writeError(w, 400, "bad_request", "cloud starts take a harness, name and prompt only")
		return
	}
	s.cloudCall(w, c, in.Kind, "", func(p extensionapi.CloudProvider, a extensionapi.CloudScope, _ string) (any, error) {
		agent, err := p.StartCloud(r.Context(), a, in.Name, in.Prompt)
		if err != nil {
			return nil, err
		}
		return pool.StartResult{ID: cloudAgent(in.Kind, agent).ID, Status: agents.LaunchRegistered, Sent: true}, nil
	})
}

func cloudRead(ctx context.Context, p extensionapi.CloudProvider, a extensionapi.CloudScope, full string, opts pool.ReadOptions) (pool.ReadResult, error) {
	kind, id, _ := pool.SplitCloudID(full)
	agent, msgs, err := p.ReadCloud(ctx, a, id)
	if err != nil {
		return pool.ReadResult{}, err
	}
	out := pool.ReadResult{Agent: cloudAgent(kind, agent), Run: 1, Runs: 1, Cursor: strconv.Itoa(len(msgs))}
	start := 0
	if opts.After != "" {
		start, err = strconv.Atoi(opts.After)
		if err != nil || start < 0 || start > len(msgs) {
			return out, errors.New("invalid cloud transcript cursor")
		}
	}
	if opts.Last > 0 {
		start = max(start, len(msgs)-opts.Last)
	}
	for _, m := range msgs[start:] {
		out.Entries = append(out.Entries, pool.Entry{Type: m.Role, Text: m.Text, Time: m.At.Format(time.RFC3339Nano)})
	}
	return out, nil
}
