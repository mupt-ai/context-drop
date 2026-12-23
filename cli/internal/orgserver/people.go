package orgserver

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// People stand beside agents in an org (see pool.Person). A person owns agents: the ones on the machines they
// added, the ones started for them from another machine (starters.go), and the hires they made,
// which the extension that keeps those knows (an extensionapi.Keeper). They are reached through the org's
// extensions, which each say how they reach whom (an extensionapi.Contacter): a message to a person, by their
// ID, goes over the first way that reaches them. The core knows no extension by name.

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
// a hire's person; else whoever it, or the agent it runs inside, was started for from another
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
	for _, p := range people {
		named[p.ID] = pool.Owner{ID: p.ID, Name: p.Name, Email: p.Email}
	}
	return func(a pool.Agent) *pool.Owner {
		if o, ok := named[who(a)]; ok {
			return &o
		}
		return nil
	}
}

// people lists an org's people as agents see them: each one's name, the machines they added, the main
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
	out := make([]pool.Person, len(list))
	at := make(map[string]int, len(list))
	for i, p := range list {
		at[p.ID] = i
		out[i] = pool.Person{ID: p.ID, Name: p.Name, Email: p.Email, Role: p.Role,
			Machines: []string{}, Agents: []pool.Owned{}, Reach: []pool.Reach{}}
	}
	known := infos(list, machines)
	for i := range out {
		out[i].Machines = append(out[i].Machines, known[i].Machines...)
		out[i].You = asker != "" && slices.Contains(known[i].Machines, asker)
	}
	who := s.owners(org)
	for _, a := range taskAgents(pool.Task(ctx), s.agents(org)) {
		if a.Role != pool.RoleMain {
			continue
		}
		if i, ok := at[who(a)]; ok {
			out[i].Agents = append(out[i].Agents, pool.Owned{ID: a.Address(), Kind: a.Kind, Status: a.Status, Name: strings.Join(strings.Fields(a.Name), " "), Cwd: a.Cwd})
		}
	}
	reach := s.reach(ctx, org, known)
	prefer, err := s.store.Preferences(org)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if r, ok := reach[out[i].ID]; ok {
			out[i].Reach = r
		}
		out[i].Prefer = prefer[out[i].ID]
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

// reach is how the org's extensions reach each of people, by user ID: the way they prefer first, while it
// reaches them, then the ways they linked themselves.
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
	prefer, err := s.store.Preferences(org)
	if err != nil {
		s.log.Warn("preferences", "org", org, "err", err)
	}
	for user, ways := range out {
		rank := func(r pool.Reach) int {
			switch {
			case r.Via == prefer[user]:
				return 0
			case r.Linked:
				return 1
			}
			return 2
		}
		slices.SortStableFunc(ways, func(a, b pool.Reach) int { return rank(a) - rank(b) })
	}
	return out
}

// findPerson returns the person name stands for among people. It is tried as each kind of name in turn,
// across everyone, and the first kind that names someone decides: "me" for the asker's person, a user ID, an
// email, a full name, then a first name. A kind that names more than one person is refused rather than guessed
// at, with their emails, which always name one.
func findPerson(org string, people []pool.Person, name string) (pool.Person, error) {
	name = strings.TrimSpace(name)
	want := strings.ToLower(strings.Join(strings.Fields(name), " "))
	if want == "" {
		return pool.Person{}, pool.Errorf("bad_request", "name a person, by their ID, name or email; people lists them")
	}
	full := func(p pool.Person) string { return strings.ToLower(strings.Join(strings.Fields(p.Name), " ")) }
	kinds := []func(pool.Person) bool{
		func(p pool.Person) bool { return want == "me" && p.You },
		func(p pool.Person) bool { return want == strings.ToLower(p.ID) },
		func(p pool.Person) bool { return want == strings.ToLower(p.Email) },
		func(p pool.Person) bool { return want == full(p) },
		func(p pool.Person) bool { first, _, _ := strings.Cut(full(p), " "); return want == first },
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
			var who []string
			for _, p := range found {
				who = append(who, p.ID+" ("+p.Name+" <"+p.Email+">)")
			}
			return pool.Person{}, pool.Errorf("bad_request", "%d people in %s are called %s: %s; name one by their ID", len(found), org, name, strings.Join(who, ", "))
		}
	}
	if want == "me" {
		return pool.Person{}, pool.Errorf("not_found", "nobody in %s added this machine", org)
	}
	return pool.Person{}, pool.Errorf("not_found", "nobody in %s is called %s; people lists who is", org, name)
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
	people, err := s.people(pool.WithTask(r.Context(), taskScope(r)), c.org, c.machine)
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

// prefer chooses the extension a message to a person in an org goes through first: one of the ways that reaches
// them now, named by its extension's name or title, or "" for the server's own order. who says whose choice it
// is: by, a person, sets their own, and an owner of the org anyone's.
func (s *Server) prefer(ctx context.Context, org, by, who, via string) (pool.Person, *pool.Error) {
	people, err := s.people(ctx, org, "")
	if err != nil {
		return pool.Person{}, pool.AsError(err)
	}
	i := slices.IndexFunc(people, func(p pool.Person) bool { return p.ID == who })
	if i < 0 {
		return pool.Person{}, pool.Errorf("not_found", "nobody in %s has the ID %s; people lists who is", org, who)
	}
	if who != by && s.store.Role(org, by) != roleOwner {
		return pool.Person{}, pool.Errorf("forbidden", "only an owner of %s chooses how someone else is reached", org)
	}
	p := people[i]
	via = strings.TrimSpace(via)
	if via != "" {
		j := slices.IndexFunc(p.Reach, func(r pool.Reach) bool { return strings.EqualFold(r.Via, via) || strings.EqualFold(r.Title, via) })
		if j < 0 {
			if len(p.Reach) == 0 {
				return pool.Person{}, pool.Errorf("bad_request", "nothing connected to %s reaches %s yet", org, p.Name)
			}
			var ways []string
			for _, r := range p.Reach {
				ways = append(ways, r.Via)
			}
			return pool.Person{}, pool.Errorf("bad_request", "%s does not reach %s; what does: %s", via, p.Name, strings.Join(ways, ", "))
		}
		via = p.Reach[j].Via
	}
	if err := s.store.SetPreference(org, who, via); err != nil {
		return pool.Person{}, pool.AsError(err)
	}
	people, err = s.people(ctx, org, "")
	if err != nil {
		return pool.Person{}, pool.AsError(err)
	}
	if i = slices.IndexFunc(people, func(p pool.Person) bool { return p.ID == who }); i < 0 {
		return pool.Person{}, pool.Errorf("not_found", "nobody in %s has the ID %s; people lists who is", org, who)
	}
	return people[i], nil
}

// handlePrefer answers `cdrop people prefer`, for the person who added the asking machine: their own way to be
// reached first, or as an owner anyone's. A mod, or an agent's machine nobody added, is nobody to choose.
func (s *Server) handlePrefer(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in pool.PreferRequest
	if !decode(w, r, &in) {
		return
	}
	machines, err := s.store.MachineOwners(c.org)
	if err != nil {
		storeError(w, err)
		return
	}
	by := machines[c.machine]
	if by == "" {
		writeError(w, http.StatusForbidden, "forbidden", "nobody in "+c.org+" added "+c.machine+", so nobody chooses from it how they are reached")
		return
	}
	who := strings.TrimSpace(in.Person)
	switch {
	case who == "me":
		who = by
	case !pool.IsPersonID(who):
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("%q is no person's ID; name someone by their ID, like u_1a2b3c, which people lists, or me", who))
		return
	}
	p, perr := s.prefer(r.Context(), c.org, by, who, in.Via)
	if perr != nil {
		writeError(w, statusFor(perr), perr.Code, perr.Message)
		return
	}
	p.You = who == by
	writeJSON(w, http.StatusOK, p)
}

// personTarget is where a message to a person goes: the first of the ways the org reaches them. A person is
// named by their ID, exactly, and only someone in this org: a name is never guessed at, since names change and
// are shared, and an ID nobody here has is refused.
func (s *Server) personTarget(ctx context.Context, org, asker, id string) (string, *pool.Error) {
	if !pool.IsPersonID(id) {
		return "", pool.Errorf("bad_request", "%q is no agent's ID or place an extension knows; a person is sent to by their ID, like u_1a2b3c, which people lists", id)
	}
	people, err := s.people(ctx, org, asker)
	if err != nil {
		return "", pool.AsError(err)
	}
	i := slices.IndexFunc(people, func(p pool.Person) bool { return p.ID == id })
	if i < 0 {
		return "", pool.Errorf("not_found", "nobody in %s has the ID %s; people lists who is", org, id)
	}
	p := people[i]
	if len(p.Reach) == 0 {
		return "", pool.Errorf("not_found", "nothing connected to %s reaches %s yet: people are reached through the org's extensions, such as by linking an account there", org, p.Name)
	}
	return p.Reach[0].Target, nil
}

// peopleText says who is in an org, a line for each person, for a tool's answer.
func peopleText(org string, people []pool.Person) string {
	if len(people) == 0 {
		return "Nobody in " + org + " has an account here, so there are only its machines and their agents."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d people in %s. Each line: ID (send takes it) · name · email · role · how a message reaches them · the agents they own.\n", len(people), org)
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
		fmt.Fprintf(&b, "\n%s · %s · %s · %s · %s · %s", p.ID, p.Name, p.Email, p.Role, reach, owns)
	}
	return b.String()
}
