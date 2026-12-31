package orgserver

import (
	"cmp"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// People stand beside agents in an org (see agentapi.Person). A person owns agents: the ones on the machines they
// added, and the ones started for them from another machine (starters.go). A hire is the org's, so nobody's.

// MachineOwners maps each machine someone added to an org to their user ID.
func (s *Store) MachineOwners(org string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT machine, user_id FROM machine_owners WHERE org = ?`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var machine, user string
		if err := rows.Scan(&machine, &user); err != nil {
			return nil, err
		}
		out[machine] = user
	}
	return out, rows.Err()
}

// keeper is the extension that keeps the org's hires, or nil on a server where none is on.
func (s *Server) keeper() sdk.Keeper {
	for _, e := range s.Extensions {
		if k, ok := e.(sdk.Keeper); ok {
			if _, on := s.registry().Get("", e.Name()); on {
				return k
			}
		}
	}
	return nil
}

// owners returns who each agent in an org belongs to, by user ID ("" for nobody), reading what it needs once:
// whoever it, or the agent it runs inside, was started for from another machine, which a start for nobody makes
// nobody; else whoever added its machine, which nobody did a hire's.
func (s *Server) owners(org string) func(a agentapi.Agent) string {
	started, err := s.store.Starters(org)
	if err != nil {
		s.log.Warn("owners", "err", err)
	}
	machines, err := s.store.MachineOwners(org)
	if err != nil {
		s.log.Warn("owners", "err", err)
	}
	return func(a agentapi.Agent) string {
		for _, id := range []string{a.ID, a.Root} {
			if by, ok := started[id]; ok && id != "" {
				return by.Person
			}
		}
		return machines[cmp.Or(a.Machine, strings.Split(a.ID, "/")[0])]
	}
}

// ownerOf returns whose each agent in an org is, as a list of agents names them: nil for nobody's, and for
// someone who is not in the org's people, as on a server without accounts.
func (s *Server) ownerOf(org string) func(a agentapi.Agent) *agentapi.Owner {
	who := s.owners(org)
	people, err := s.people(org)
	if err != nil {
		s.log.Warn("owners", "err", err)
	}
	named := map[string]agentapi.Owner{}
	for _, p := range people {
		named[p.ID] = p.owner()
	}
	return func(a agentapi.Agent) *agentapi.Owner {
		if o, ok := named[who(a)]; ok {
			return &o
		}
		return nil
	}
}

func (p Person) owner() agentapi.Owner {
	return agentapi.Owner{ID: p.ID, Handle: p.Handle, Name: p.Name, Email: p.Email}
}

// people lists an org's people, owners first, each with the name they go by and the machines they added.
func (s *Server) people(org string) ([]Person, error) {
	people, err := s.store.People(org)
	if err != nil {
		return nil, err
	}
	machines, err := s.store.MachineOwners(org)
	if err != nil {
		return nil, err
	}
	handles, err := s.handles(org, people)
	if err != nil {
		return nil, err
	}
	for i := range people {
		people[i].Handle, people[i].Machines = handles[people[i].ID], []string{}
		for machine, user := range machines {
			if user == people[i].ID {
				people[i].Machines = append(people[i].Machines, machine)
			}
		}
		slices.Sort(people[i].Machines)
	}
	return people, nil
}

// peopleAndGroups are the members of an org that are no agents, as a list has them. asker is the person who asks, or "".
func (s *Server) peopleAndGroups(org, asker string) ([]agentapi.Listed, error) {
	people, err := s.people(org)
	if err != nil {
		return nil, err
	}
	groups, err := s.store.Groups(org)
	if err != nil {
		return nil, err
	}
	agents, ids, err := s.store.APIAgents(org)
	if err != nil {
		return nil, err
	}
	called := map[string]string{}
	for _, a := range agentapi.Listing(agents) {
		called[ids[a.ID]] = a.TypedAs()
	}
	var out []agentapi.Listed
	for _, p := range people {
		self := p.owner()
		called[p.ID] = p.Handle
		out = append(out, agentapi.Listed{Agent: agentapi.Agent{ID: p.Handle, Kind: agentapi.KindPerson, Name: p.Name}, Owner: &self, You: p.ID == asker})
	}
	for _, g := range groups {
		in := []string{}
		for _, m := range g.Members {
			in = append(in, cmp.Or(called[m], m))
		}
		slices.Sort(in)
		out = append(out, agentapi.Listed{Agent: agentapi.Agent{ID: g.Name, Kind: agentapi.KindGroup, Name: strings.Join(in, ", ")}})
	}
	return out, nil
}
