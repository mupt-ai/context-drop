package orgserver

import (
	"net/http"

	"contextdrop.dev/context-drop/internal/pool"
)

func taskScope(r *http.Request) pool.TaskScope { return pool.TaskScope(r.Header.Get(pool.TaskHeader)) }

func taskAgents(scope pool.TaskScope, all []pool.Agent) []pool.Agent {
	if scope == "" {
		return all
	}
	var out []pool.Agent
	for _, a := range all {
		if scope.Allows(a.Group) {
			out = append(out, a)
		}
	}
	return out
}

// Resolve aliases before comparing groups. A new, ungrouped session may
// not have reached the directory yet; the daemon checks live membership too.
func (s *Server) taskTarget(r *http.Request, org, id string) (string, string, string, error) {
	full, machine, session, err := s.resolveAgent(org, id)
	scope := taskScope(r)
	if err != nil || scope == "" {
		return full, machine, session, err
	}
	group := ""
	for _, a := range s.agents(org) {
		if a.ID == full {
			group = a.Group
			break
		}
	}
	if !scope.Allows(group) {
		return "", "", "", pool.Errorf("not_found", "no live agent %s", id)
	}
	return full, machine, session, nil
}
