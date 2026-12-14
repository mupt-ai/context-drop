package orgserver

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// People stand beside agents in an org (see pool.Person). A person owns agents: the ones on the machines they
// added, the ones started for them from another machine (starters.go), and the persistent agents they made,
// which the extension that keeps those knows (an extensionapi.Keeper). They are reached through the org's
// extensions, which each say how they reach whom (an extensionapi.Contacter): a message to a person's address
// goes over the first way that reaches them. The core knows no extension by name.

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

// owners returns who each agent in an org belongs to, by user ID ("" for nobody), reading what it needs once:
// a persistent agent's person; else whoever it, or the agent it runs inside, was started for from another
// machine, which a start for nobody makes nobody; else whoever added its machine.
func (s *Server) owners(org string) func(a pool.Agent) string {
	kept := map[string]string{}
	for _, e := range s.Extensions {
		if k, ok := e.(extensionapi.Keeper); ok {
			for machine, user := range k.AgentOwners(org) {
				kept[machine] = user
			}
		}
	}
	started, err := s.store.Starters(org)
	if err != nil {
		s.log.Warn("owners", "err", err)
	}
	machines, err := s.store.MachineOwners(org)
	if err != nil {
		s.log.Warn("owners", "err", err)
	}
	return func(a pool.Agent) string {
		machine := firstOf(a.Machine, strings.Split(a.ID, "/")[0])
		if pool.IsAgentMachine(machine) {
			return kept[machine]
		}
		for _, id := range []string{a.ID, a.Root} {
			if by, ok := started[id]; ok && id != "" {
				return by.Person
			}
		}
		return machines[machine]
	}
}

// ownerOf returns whose each agent in an org is, as a list of agents names them: nil for nobody's, and for
// someone who is not in the org's people, as on a server without accounts.
func (s *Server) ownerOf(org string) func(a pool.Agent) *pool.Owner {
	who := s.owners(org)
	people, err := s.store.People(org)
	if err != nil {
		s.log.Warn("owners", "err", err)
	}
	named := map[string]pool.Owner{}
	for id, p := range addressed(people) {
		named[id] = pool.Owner{Name: p.Name, Address: p.addr}
	}
	return func(a pool.Agent) *pool.Owner {
		if o, ok := named[who(a)]; ok {
			return &o
		}
		return nil
	}
}

type addressedPerson struct {
	Person
	addr string
}

// handleChars are what a handle keeps of an email's name.
var handleChars = regexp.MustCompile(`[^a-z0-9._-]+`)

// addressed gives each person their address: person:HANDLE, the handle the name part of their email, unless
// that is another person's in the org too, when it is their user ID.
func addressed(people []Person) map[string]addressedPerson {
	handle := func(p Person) string {
		name, _, _ := strings.Cut(strings.ToLower(p.Email), "@")
		return strings.Trim(handleChars.ReplaceAllString(name, "-"), "-.")
	}
	taken := map[string]int{}
	for _, p := range people {
		taken[handle(p)]++
	}
	out := make(map[string]addressedPerson, len(people))
	for _, p := range people {
		h := handle(p)
		if h == "" || taken[h] > 1 || strings.HasPrefix(h, "u_") {
			h = p.ID
		}
		out[p.ID] = addressedPerson{Person: p, addr: pool.PersonPrefix + h}
	}
	return out
}

// people lists an org's people as agents see them: each one's address, the machines they added, the main
// agents that are theirs, and how the org's extensions reach them. asker is the machine asking, whose person
// is You.
func (s *Server) people(ctx context.Context, org, asker string) ([]pool.Person, error) {
	list, err := s.store.People(org)
	if err != nil {
		return nil, err
	}
	machines, err := s.store.MachineOwners(org)
	if err != nil {
		return nil, err
	}
	addr := addressed(list)
	out := make([]pool.Person, len(list))
	at := make(map[string]int, len(list))
	for i, p := range list {
		at[p.ID] = i
		out[i] = pool.Person{ID: p.ID, Address: addr[p.ID].addr, Name: p.Name, Email: p.Email, Role: p.Role,
			Machines: []string{}, Agents: []pool.Owned{}, Reach: []pool.Reach{}}
	}
	known := infos(list, machines)
	for i := range out {
		out[i].Machines = append(out[i].Machines, known[i].Machines...)
		out[i].You = asker != "" && slices.Contains(known[i].Machines, asker)
	}
	who := s.owners(org)
	for _, a := range s.agents(org) {
		if a.Role != pool.RoleMain {
			continue
		}
		if i, ok := at[who(a)]; ok {
			out[i].Agents = append(out[i].Agents, pool.Owned{ID: a.Address(), Kind: a.Kind, Status: a.Status, Name: strings.Join(strings.Fields(a.Name), " "), Cwd: a.Cwd})
		}
	}
	reach := s.reach(ctx, org, known)
	for i := range out {
		if r, ok := reach[out[i].ID]; ok {
			out[i].Reach = r
		}
	}
	return out, nil
}

// infos are an org's people as its extensions are told of them, with the machines each added.
func infos(people []Person, machines map[string]string) []extensionapi.PersonInfo {
	out := make([]extensionapi.PersonInfo, len(people))
	at := make(map[string]int, len(people))
	for i, p := range people {
		at[p.ID] = i
		out[i] = extensionapi.PersonInfo{UserID: p.ID, Name: p.Name, Email: p.Email}
	}
	for machine, user := range machines {
		if i, ok := at[user]; ok {
			out[i].Machines = append(out[i].Machines, machine)
		}
	}
	for i := range out {
		slices.Sort(out[i].Machines)
	}
	return out
}

// reach is how the org's extensions reach each of people, by user ID: the ways they linked themselves first.
func (s *Server) reach(ctx context.Context, org string, people []extensionapi.PersonInfo) map[string][]pool.Reach {
	out := map[string][]pool.Reach{}
	s.syncOrgExtensions(org)
	for _, e := range s.Extensions {
		c, ok := e.(extensionapi.Contacter)
		if !ok {
			continue
		}
		title := e.Name()
		if b, ok := s.registry().Get(org, e.Name()); ok && b.Manifest().Title != "" {
			title = b.Manifest().Title
		}
		for _, contact := range c.Contacts(ctx, org, people) {
			if e.Owns(contact.Target) {
				out[contact.UserID] = append(out[contact.UserID], pool.Reach{Via: e.Name(), Title: title, Target: contact.Target, Handle: contact.Handle, Linked: contact.Linked})
			}
		}
	}
	for _, ways := range out {
		slices.SortStableFunc(ways, func(a, b pool.Reach) int {
			switch {
			case a.Linked == b.Linked:
				return 0
			case a.Linked:
				return -1
			}
			return 1
		})
	}
	return out
}

// findPerson returns the person name stands for among people. An address (person:HANDLE) is only ever the
// person whose address it is. Anything else is tried as each kind of name in turn, across everyone, and the
// first kind that names someone decides: "me" for the asker's person, a handle or user ID, an email, a full
// name, then a first name. A kind that names more than one person is refused rather than guessed at.
func findPerson(org string, people []pool.Person, name string) (pool.Person, error) {
	name = strings.TrimSpace(name)
	want := strings.ToLower(strings.Join(strings.Fields(strings.TrimPrefix(name, pool.PersonPrefix)), " "))
	if want == "" {
		return pool.Person{}, pool.Errorf("bad_request", "name a person: person:HANDLE, an email, or a name; people lists them")
	}
	handle := func(p pool.Person) string { return strings.ToLower(strings.TrimPrefix(p.Address, pool.PersonPrefix)) }
	full := func(p pool.Person) string { return strings.ToLower(strings.Join(strings.Fields(p.Name), " ")) }
	kinds := []func(pool.Person) bool{
		func(p pool.Person) bool { return want == handle(p) || want == strings.ToLower(p.ID) },
	}
	if !pool.IsPersonAddress(name) {
		kinds = append([]func(pool.Person) bool{func(p pool.Person) bool { return want == "me" && p.You }}, kinds...)
		kinds = append(kinds,
			func(p pool.Person) bool { return want == strings.ToLower(p.Email) },
			func(p pool.Person) bool { return want == full(p) },
			func(p pool.Person) bool { first, _, _ := strings.Cut(full(p), " "); return want == first })
	}
	for _, named := range kinds {
		var found []pool.Person
		for _, p := range people {
			if named(p) {
				found = append(found, p)
			}
		}
		switch {
		case len(found) == 1:
			return found[0], nil
		case len(found) > 1:
			var addrs []string
			for _, p := range found {
				addrs = append(addrs, p.Address)
			}
			return pool.Person{}, pool.Errorf("bad_request", "%d people in %s go by %s: %s", len(found), org, name, strings.Join(addrs, ", "))
		}
	}
	if want == "me" && !pool.IsPersonAddress(name) {
		return pool.Person{}, pool.Errorf("not_found", "nobody in %s added this machine", org)
	}
	return pool.Person{}, pool.Errorf("not_found", "nobody in %s is %s; people lists who is", org, name)
}

// handlePeople answers `cdrop people`: the org's people, or the one asked for.
func (s *Server) handlePeople(w http.ResponseWriter, r *http.Request, c caller) {
	if !allowed(w, c, "list") {
		return
	}
	var in pool.PeopleRequest
	if !decode(w, r, &in) {
		return
	}
	people, err := s.people(r.Context(), c.org, c.machine)
	if err != nil {
		storeError(w, err)
		return
	}
	if in.Person != "" {
		p, err := findPerson(c.org, people, in.Person)
		if err != nil {
			perr := pool.AsError(err)
			writeError(w, statusFor(perr), perr.Code, perr.Message)
			return
		}
		people = []pool.Person{p}
	}
	writeJSON(w, http.StatusOK, people)
}

// personTarget is where a message to a person's address goes: the first of the ways the org reaches them.
func (s *Server) personTarget(ctx context.Context, org, asker, address string) (string, *pool.Error) {
	people, err := s.people(ctx, org, asker)
	if err != nil {
		return "", pool.AsError(err)
	}
	p, err := findPerson(org, people, address)
	if err != nil {
		return "", pool.AsError(err)
	}
	if len(p.Reach) == 0 {
		return "", pool.Errorf("not_found", "nothing connected to %s reaches %s yet: they are reached through the org's extensions, once they link an account there", org, p.Name)
	}
	return p.Reach[0].Target, nil
}

// peopleText says who is in an org, a line for each person, for a tool's answer.
func peopleText(org string, people []pool.Person) string {
	if len(people) == 0 {
		return "Nobody in " + org + " has an account here, so there are only its machines and their agents."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d people in %s. Each line: address (for send) · name · role · how a message reaches them · the agents they own.\n", len(people), org)
	for _, p := range people {
		reach := "not reachable yet"
		if len(p.Reach) > 0 {
			var ways []string
			for _, r := range p.Reach {
				ways = append(ways, firstOf(r.Title, r.Via)+" "+firstOf(r.Handle, r.Target))
			}
			reach = strings.Join(ways, ", ")
		}
		var agents []string
		for _, a := range p.Agents {
			agents = append(agents, a.ID)
		}
		owns := "no agents"
		if len(agents) > 0 {
			owns = "owns " + strings.Join(agents, ", ")
		}
		fmt.Fprintf(&b, "\n%s · %s · %s · %s · %s", p.Address, p.Name, p.Role, reach, owns)
	}
	return b.String()
}
