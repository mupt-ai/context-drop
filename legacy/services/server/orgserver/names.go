package orgserver

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/services/server/db"
)

// A name means one thing in an org. A person has a handle, made from their email, and a group is a name for
// several people and agents. Hires go by theirs too: a new person or group takes no hire's name, nor a new hire
// theirs.

const nameSchema = `
CREATE TABLE IF NOT EXISTS names (
	org TEXT NOT NULL,
	name TEXT NOT NULL,
	member TEXT NOT NULL,
	PRIMARY KEY (org, name)
);
CREATE UNIQUE INDEX IF NOT EXISTS names_member ON names(org, member);
CREATE TABLE IF NOT EXISTS group_members (
	org TEXT NOT NULL,
	group_id TEXT NOT NULL,
	member TEXT NOT NULL,
	PRIMARY KEY (org, group_id, member)
)`

const (
	groupPrefix = "group_"
	// maxGroup is how many members a group has at most: a message to it goes to each of them.
	maxGroup = 100
	// handleLength leaves room for the number a taken handle gets (-2).
	handleLength = 32
)

var (
	nameShape  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}$`)
	notInNames = regexp.MustCompile(`[^a-z0-9]+`)
)

var errGroupSize = fmt.Errorf("%w: a group has 1 to %d members", errBadRequest, maxGroup)

// Group is a name for several members: people by their IDs, and agents by the IDs the API gives them, which
// stay theirs as they go from one session to the next.
type Group struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Members []string `json:"members"`
}

// named is the ID of the person or group a name stands for, or "". It may be the first anyone types of someone
// who has no handle yet.
func (s *Server) named(org, name string) (string, error) {
	member, err := s.store.named(org, name)
	if member != "" || err != nil || !nameShape.MatchString(name) {
		return member, err
	}
	people, err := s.store.People(org)
	if err != nil {
		return "", err
	}
	if _, err := s.handles(org, people); err != nil {
		return "", err
	}
	return s.store.named(org, name)
}

func (s *Store) named(org, name string) (member string, err error) {
	err = s.db.QueryRow(`SELECT member FROM names WHERE org = ? AND name = ?`, org, name).Scan(&member)
	if db.NoRows(err) {
		return "", nil
	}
	return member, err
}

// setName gives a person or group a name in place of the one it had; it fails with ErrExists when the name is
// another's.
func setName(tx *db.Tx, org, name, member string) error {
	if _, err := tx.Exec(`DELETE FROM names WHERE org = ? AND member = ?`, org, member); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO names VALUES (?, ?, ?)`, org, name, member)
	if db.Duplicate(err) {
		return fmt.Errorf("the name %s %w in %s", name, ErrExists, org)
	}
	return err
}

// mayBeNamed says why a person or group may not have a name, if it is not that another person or group has it.
func (s *Server) mayBeNamed(org, name string) error {
	switch {
	case !nameShape.MatchString(name), agentapi.IsAgentMachine(name), agentapi.ValidSessionID(name):
		return fmt.Errorf("%w: a name is up to 39 lowercase letters, digits, and dashes, and none that an agent could have", errBadRequest)
	case name == "me", name == "all":
		return fmt.Errorf("%w: %s means something else", errBadRequest, name)
	}
	hire, perr := s.hireNamed(org, name)
	switch {
	case perr != nil:
		return perr
	case hire != "":
		return fmt.Errorf("%w: %s is a hire", errBadRequest, name)
	}
	return nil
}

// mayTake is mayBeNamed for a name someone asks for. Whoever just joined gets the handle from their email first.
func (s *Server) mayTake(org, name string) error {
	if _, err := s.named(org, name); err != nil {
		return err
	}
	return s.mayBeNamed(org, name)
}

// hireNamed is the full ID of the hire that goes by a name (ops), or "" when none does.
func (s *Server) hireNamed(org, name string) (string, *agentapi.Error) {
	address := agentapi.AgentPrefix + name
	if !agentapi.IsAgentAddress(address) {
		return "", nil
	}
	id, perr := s.address(org, address)
	if perr != nil && perr.Code == "not_found" || id == address {
		return "", nil
	}
	return id, perr
}

// Named reports whether a person or group has a name, which a hire then may not have.
func (h host) Named(org, name string) (bool, error) {
	member, err := h.s.named(org, name)
	return member != "", err
}

// handles are the names an org's people go by, by user ID. Someone who has none yet, as they joined since the
// last look, is given one from their email.
func (s *Server) handles(org string, people []Person) (map[string]string, error) {
	have, err := s.store.handles(org)
	if err != nil {
		return nil, err
	}
	for _, p := range people {
		base := newHandle(p.Email)
		for n := 1; have[p.ID] == ""; n++ {
			name := base
			if n > 1 {
				name = fmt.Sprintf("%s-%d", base, n)
			}
			if err := s.mayBeNamed(org, name); errors.Is(err, errBadRequest) {
				continue
			} else if err != nil {
				return nil, err
			}
			res, err := s.store.db.Exec(`INSERT INTO names VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, org, name, p.ID)
			if err != nil {
				return nil, err
			}
			if made, _ := res.RowsAffected(); made == 1 {
				have[p.ID] = name
				s.store.changed.Store(true)
				continue
			}
			// The name is taken, or another server gave them theirs meanwhile.
			if have, err = s.store.handles(org); err != nil {
				return nil, err
			}
		}
	}
	return have, nil
}

// typed is what people type for the member whose ID the API gives, and anything else as it is.
func (s *Store) typed(org, id string) (string, error) {
	ids, err := s.sessions(org, []string{id})
	if err != nil {
		return "", err
	}
	name := ids[0]
	err = s.db.QueryRow(`SELECT name FROM names WHERE org = ? AND member = ?`, org, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return name, err
}

func (s *Store) handles(org string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT member, name FROM names WHERE org = ? AND member LIKE 'u%'`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var member, name string
		if err := rows.Scan(&member, &name); err != nil {
			return nil, err
		}
		out[member] = name
	}
	return out, rows.Err()
}

// newHandle is the name a person's email suggests: what is before the @, as a name may be written.
func newHandle(email string) string {
	before, _, _ := strings.Cut(strings.ToLower(email), "@")
	name := strings.Trim(notInNames.ReplaceAllString(before, "-"), "-")
	name = strings.TrimRight(name[:min(len(name), handleLength)], "-")
	if name == "" || agentapi.IsAgentMachine(name+"-") { // agent-2 is no name for a person either
		return "person"
	}
	return name
}

// Groups lists an org's groups by name, each with its members.
func (s *Store) Groups(org string) ([]Group, error) {
	rows, err := s.db.Query(`SELECT n.member, n.name, COALESCE(g.member, '') FROM names n LEFT JOIN group_members g ON g.org = n.org AND g.group_id = n.member
		WHERE n.org = ? AND n.member LIKE 'group%' ORDER BY n.name, g.member`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Group{}
	for rows.Next() {
		var id, name, member string
		if err := rows.Scan(&id, &name, &member); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].ID != id {
			out = append(out, Group{ID: id, Name: name, Members: []string{}})
		}
		if member != "" { // else everyone in it has left
			out[len(out)-1].Members = append(out[len(out)-1].Members, member)
		}
	}
	return out, rows.Err()
}

// SetGroup makes the group called name, or changes who is in it: whoever each of members names, so a group named
// in another adds the members it has now. me is the person who asks. Only a signed-in person, or a key of
// theirs, makes and changes groups: agents only send to them.
func (s *Server) SetGroup(org, me, name string, members []string) (Group, error) {
	if err := s.mayTake(org, name); err != nil {
		return Group{}, err
	}
	if len(members) > maxGroup {
		return Group{}, errGroupSize
	}
	_, lasting, err := s.store.APIAgents(org)
	if err != nil {
		return Group{}, err
	}
	g := Group{ID: groupPrefix + newID(), Name: name}
	for _, typed := range members {
		ids, perr := s.resolve(org, me, typed)
		if perr != nil {
			return Group{}, perr
		}
		for _, id := range ids {
			if isAgent(id) {
				full, _, _, err := s.resolveAgent(org, id)
				if err != nil {
					return Group{}, err
				}
				id = lasting[full]
			}
			if id == "" || !agentapi.IsPersonID(id) && !isAgent(id) {
				return Group{}, fmt.Errorf("%w: %s is no person or main agent", errBadRequest, typed)
			}
			if !slices.Contains(g.Members, id) {
				g.Members = append(g.Members, id)
			}
		}
	}
	if len(g.Members) == 0 || len(g.Members) > maxGroup {
		return Group{}, errGroupSize
	}
	err = s.store.inOrg(org, func(tx *db.Tx) error {
		var was string
		err := tx.QueryRow(`SELECT member FROM names WHERE org = ? AND name = ?`, org, name).Scan(&was)
		switch {
		case db.NoRows(err):
			if err := setName(tx, org, name, g.ID); err != nil {
				return err
			}
		case err != nil:
			return err
		case !strings.HasPrefix(was, groupPrefix):
			return fmt.Errorf("the name %s %w in %s: it is a person's", name, ErrExists, org)
		default:
			g.ID = was
			if _, err := tx.Exec(`DELETE FROM group_members WHERE org = ? AND group_id = ?`, org, was); err != nil {
				return err
			}
		}
		for _, m := range g.Members {
			if _, err := tx.Exec(`INSERT INTO group_members VALUES (?, ?, ?)`, org, g.ID, m); err != nil {
				return err
			}
		}
		return nil
	})
	return g, err
}

// DeleteGroup deletes the group called name.
func (s *Store) DeleteGroup(org, name string) error {
	return s.inOrg(org, func(tx *db.Tx) error {
		var id string
		err := tx.QueryRow(`DELETE FROM names WHERE org = ? AND name = ? AND member LIKE 'group%' RETURNING member`, org, name).Scan(&id)
		if db.NoRows(err) {
			return fmt.Errorf("group %s %w in %s", name, ErrNotFound, org)
		} else if err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM group_members WHERE org = ? AND group_id = ?`, org, id)
		return err
	})
}

// resolve returns the IDs of the members a word someone typed stands for: a person, an agent, or everyone in a
// group. me is the person who asks, or "". It is tried in turn as a member's ID, the name of a person or a
// group, a hire's name, an agent's address, and a place one of the org's extensions sends to, which is
// returned as it is. An agent may be gone all the same: resolveAgent says so.
func (s *Server) resolve(org, me, typed string) ([]string, *agentapi.Error) {
	typed = strings.TrimSpace(typed)
	id, name := typed, strings.ToLower(typed)
	if name == "me" && me == "" {
		return nil, agentapi.Errorf("not_found", "nobody in %s added this machine, so it is nobody's", org)
	} else if name == "me" {
		id = me
	} else if member, err := s.named(org, name); err != nil {
		return nil, agentapi.AsError(err)
	} else if member != "" {
		id = member
	}
	switch {
	case agentapi.IsPersonID(id) && s.store.Role(org, id) != "":
		return []string{id}, nil
	case strings.HasPrefix(id, groupPrefix):
		groups, err := s.store.Groups(org)
		if err != nil {
			return nil, agentapi.AsError(err)
		}
		if i := slices.IndexFunc(groups, func(g Group) bool { return g.ID == id }); i >= 0 {
			members, err := s.store.sessions(org, groups[i].Members)
			if err != nil {
				return nil, agentapi.AsError(err)
			}
			return members, nil
		}
	case isAgent(id):
		at, err := s.store.sessions(org, []string{id})
		if err != nil {
			return nil, agentapi.AsError(err)
		}
		return at, nil
	}
	if hire, perr := s.hireNamed(org, name); hire != "" || perr != nil {
		return []string{hire}, perr
	}
	s.syncOrgExtensions(org)
	if _, ok := s.registry().Owns(org, id); ok {
		return []string{id}, nil
	}
	return nil, agentapi.Errorf("not_found", "nobody and nothing in %s is called %q; `cdrop list` shows who is", org, typed)
}

// isAgent reports whether id is an agent's: its org ID, the API's, or a hire's address.
func isAgent(id string) bool {
	_, _, ok := agentapi.SplitID(id)
	return ok || agentapi.IsAgentAddress(id) || isLasting(id)
}

func (s *Server) registerNames(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/handle", s.webAPI(person, s.handleWebSetHandle))
	mux.HandleFunc("PUT /api/groups/{name}", s.webAPI(person, s.handleWebSetGroup))
	mux.HandleFunc("DELETE /api/groups/{name}", s.webAPI(person, s.handleWebDeleteGroup))
}

// handleWebSetHandle changes the name the person signed in goes by.
func (s *Server) handleWebSetHandle(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &in) {
		return
	}
	err := s.mayTake(org, in.Name)
	if err == nil {
		err = s.store.inOrg(org, func(tx *db.Tx) error { return setName(tx, org, in.Name, c.user.ID) })
	}
	if err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleWebSetGroup(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Members []string `json:"members"`
	}
	if !decode(w, r, &in) {
		return
	}
	g, err := s.SetGroup(org, c.user.ID, r.PathValue("name"), in.Members)
	if err != nil {
		storeError(w, err)
		return
	}
	s.record(r, org, Event{Event: evChanged, Actor: c.user.Name, Target: "the group " + g.Name})
	writeJSON(w, http.StatusOK, g)
}

func (s *Server) handleWebDeleteGroup(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	name := r.PathValue("name")
	if err := s.store.DeleteGroup(org, name); err != nil {
		storeError(w, err)
		return
	}
	s.record(r, org, Event{Event: evChanged, Actor: c.user.Name, Target: "the group " + name, Detail: "deleted"})
	w.WriteHeader(http.StatusNoContent)
}
