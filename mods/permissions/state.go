package permissions

import (
	"regexp"
	"slices"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/permissions/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

var (
	principal = regexp.MustCompile(`^(person|machine|agent|key):[A-Za-z0-9_-][A-Za-z0-9_.-]{0,127}$`)
	roleName  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	qualified = regexp.MustCompile(`^([a-z][a-z0-9-]{0,39})\.[A-Za-z][A-Za-z0-9_-]*$`)
)

func invalid(message string) error { return &modkit.Error{Code: "invalid_input", Message: message} }
func denied() error                { return &modkit.Error{Code: "denied", Message: "permission denied"} }

type record struct {
	Revision  string        `json:"revision"`
	Directory api.Directory `json:"directory"`
}

// snapshot and all referenced slices and maps are immutable once published.
type snapshot struct {
	record
	grants map[string]api.Assignment
	// A direct grant has an empty source. Delegations depend on a live parent holder.
	sources    map[string]map[api.Scope][]string
	delegators map[string]bool
}

func validScope(s api.Scope) bool {
	if s.Action != "invoke" && s.Action != "subscribe" && s.Action != "publish" {
		return false
	}
	m := qualified.FindStringSubmatch(s.Name)
	return len(s.Name) <= 128 && m != nil && m[1] != api.Name && m[1] != storage.Name
}

func validateScopes(scopes []api.Scope) bool {
	seen := map[api.Scope]bool{}
	for _, s := range scopes {
		if !validScope(s) || seen[s] {
			return false
		}
		seen[s] = true
	}
	return len(scopes) > 0
}

func compile(r record) (*snapshot, error) {
	d := r.Directory
	if !principal.MatchString(d.Owner) || !isPerson(d.Owner) || d.Roles == nil || d.Grants == nil {
		return nil, invalid("invalid directory")
	}
	roles := map[string][]api.Scope{}
	for _, role := range d.Roles {
		if !roleName.MatchString(role.Name) || roles[role.Name] != nil || !validateScopes(role.Scopes) {
			return nil, invalid("invalid or duplicate role or scopes")
		}
		roles[role.Name] = role.Scopes
	}
	s := &snapshot{record: r, grants: map[string]api.Assignment{}, sources: map[string]map[api.Scope][]string{}, delegators: map[string]bool{}}
	for _, g := range d.Grants {
		if g.ID == "" || s.grants[g.ID].ID != "" || !principal.MatchString(g.Principal) || roles[g.Role] == nil {
			return nil, invalid("invalid grant or unknown role")
		}
		s.grants[g.ID] = g
	}
	for _, g := range d.Grants {
		scopes := roles[g.Role]
		source := ""
		if g.Parent != "" {
			parent, ok := s.grants[g.Parent]
			if !ok || !parent.Delegable || parent.Parent != "" || parent.Role != g.Role || parent.Principal == g.Principal || g.Delegable || !validateScopes(g.Scopes) {
				return nil, invalid("invalid delegation")
			}
			for _, scope := range g.Scopes {
				if !slices.Contains(scopes, scope) {
					return nil, denied()
				}
			}
			scopes = g.Scopes
			source = parent.Principal
		} else if len(g.Scopes) > 0 {
			return nil, invalid("unexpected grant scopes")
		}
		if g.Delegable {
			s.delegators[g.Principal] = true
		}
		if s.sources[g.Principal] == nil {
			s.sources[g.Principal] = map[api.Scope][]string{}
		}
		for _, scope := range scopes {
			s.sources[g.Principal][scope] = append(s.sources[g.Principal][scope], source)
		}
	}
	return s, nil
}
