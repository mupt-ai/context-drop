package orgserver

import (
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/services/server/db"
)

// Who may take a machine out of an org. A person does it in the console: an owner removes any machine,
// a member the ones they added. A machine does it with `cdrop machines rm`, or in the console
// session `cdrop web` opened for it: machines already hold full power over a machine that takes
// messages from the whole org, since a message becomes its agents' next prompt, so any of them may
// remove it. One that chose `--accept mine` or `none` is removed only by the machines added by the
// person who added it; any other machine needs an owner's approval (see approvals.go), and in an org
// with no owner to ask is refused. A machine never removes itself this way: `cdrop leave` also
// forgets the org on the machine and stops its daemon's service.

// Machines lists an org's machines, whether each is connected now, and when each last reported.
func (s *Store) Machines(org string) ([]agentapi.MachineInfo, error) {
	rows, err := s.db.Query(`SELECT m.name, m.joined_at, COALESCE(p.seen, 0), CASE WHEN v.seen > ? THEN 1 ELSE 0 END,
			COALESCE(u.name, ''), COALESCE(u.id, ''), m.accept, m.added_by, m.node_name, m.allow_start
		FROM machines m
		LEFT JOIN presence p ON p.org = m.org AND p.machine = m.name
		LEFT JOIN servers v ON v.id = p.server
		LEFT JOIN machine_owners o ON o.org = m.org AND o.machine = m.name
		LEFT JOIN users u ON u.id = o.user_id
		WHERE m.org = ? ORDER BY m.name`, time.Now().Add(-serverTTL).UnixMilli(), org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []agentapi.MachineInfo{}
	for rows.Next() {
		var m agentapi.MachineInfo
		var live int
		var addedBy, allowStart string
		if err := rows.Scan(&m.Name, &m.JoinedAt, &m.LastSeen, &live, &m.AddedBy, &m.AddedByID, &m.Accept, &addedBy, &m.Node, &allowStart); err != nil {
			return nil, err
		}
		if allowStart != "" && allowStart != agentapi.StartNobody {
			m.AllowStart = strings.Split(allowStart, ",")
		}
		m.Online = live == 1
		if !strings.HasPrefix(addedBy, "u_") { // a person's ID; machine names have no underscore
			m.AddedByMachine = addedBy
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// remover is who asks about removing machines: a person signed in to the console, with their role in
// the org, or a machine.
type remover struct {
	user    *User
	role    string
	machine string
}

// refusal is why by may not remove m, one of the org's machines, or nil when it may. askOwner is set
// when a machine is refused only because m chose whose messages it takes, which an owner can overrule.
func refusal(org string, by remover, machines []agentapi.MachineInfo, m agentapi.MachineInfo) (perr *agentapi.Error, askOwner bool) {
	if by.user != nil {
		if by.role == roleOwner || m.AddedByID == by.user.ID {
			return nil, false
		}
		return agentapi.Errorf("forbidden", "only an owner of %s, or whoever added %s, removes it", org, m.Name), false
	}
	if m.Name == by.machine {
		return agentapi.Errorf("bad_request", "%s is this machine; run `cdrop leave` on it instead", m.Name), false
	}
	if m.Accept == "" || m.Accept == agentapi.AcceptOrg {
		return nil, false
	}
	for _, mine := range machines {
		if mine.Name == by.machine && mine.AddedByID != "" && mine.AddedByID == m.AddedByID {
			return nil, false
		}
	}
	if m.Accept == agentapi.AcceptMine {
		return agentapi.Errorf("forbidden", "%s only accepts messages from its owner's machines, so only they can remove it", m.Name), true
	}
	return agentapi.Errorf("forbidden", "%s does not accept messages, so only a machine added by the same person can remove it", m.Name), true
}

// allowStartSaid is what a daemon's AllowStartHeader says, as the store keeps it: the list, agentapi.StartNobody,
// or empty for a daemon that sent none or one that does not read as a list.
func allowStartSaid(header string) string {
	if header == agentapi.StartNobody {
		return header
	}
	for _, who := range strings.Split(header, ",") {
		if !agentapi.ValidStarter(who) {
			return ""
		}
	}
	return header
}

// startable reports whether by, a machine, may start agents on m: it is m, or m's daemon lists it. It is
// what m's daemon would decide (local.Shared.Start), from the origin the server would vouch for.
func startable(by string, machines []agentapi.MachineInfo, m agentapi.MachineInfo) bool {
	if by == "" {
		return false
	}
	if m.Name == by {
		return true
	}
	origin := &agentapi.Origin{Machine: by}
	for _, mine := range machines {
		if mine.Name == by {
			origin.Owner = mine.AddedByID
			origin.SameOwner = mine.AddedByID != "" && mine.AddedByID == m.AddedByID
		}
	}
	return agentapi.MayStart(m.AllowStart, m.Name, origin)
}

// machinesFor lists an org's machines for by, with how many of the org's listed agents each runs,
// whether by may remove it, and whether by, a machine, may start agents on it.
func (s *Server) machinesFor(org string, by remover, agents []agentapi.Agent) ([]agentapi.MachineInfo, error) {
	list, err := s.store.Machines(org)
	if err != nil {
		return nil, err
	}
	count := map[string]int{}
	for _, a := range agents {
		if listed(a) {
			count[a.Machine]++
		}
	}
	for i := range list {
		list[i].Agents = count[list[i].Name]
		perr, _ := refusal(org, by, list, list[i])
		list[i].Removable = perr == nil
		list[i].Startable = startable(by.machine, list, list[i])
	}
	return list, nil
}

// removeMachine takes a machine out of the org for by, and reports whether it did; when not, it has
// answered the request. The machine's credential stops working, its dashboard sessions end, and its
// daemon is disconnected and told who removed it.
func (s *Server) removeMachine(w http.ResponseWriter, r *http.Request, org, name string, by remover) bool {
	list, err := s.store.Machines(org)
	if err != nil {
		storeError(w, err)
		return false
	}
	var target *agentapi.MachineInfo
	actor, vouching := by.machine, ""
	for i, m := range list {
		if m.Name == name {
			target = &list[i]
		}
		if by.user == nil && m.Name == by.machine {
			vouching = m.AddedBy
		}
	}
	if by.user != nil {
		actor = by.user.Name
	}
	if target == nil {
		writeError(w, http.StatusNotFound, "not_found", "no machine named "+name+" in org "+org)
		return false
	}
	if perr, askOwner := refusal(org, by, list, *target); perr != nil {
		owned, err := s.store.HasOwner(org)
		switch {
		case !askOwner:
			fail(w, perr)
			return false
		case err != nil:
			storeError(w, err)
			return false
		case owned:
			if !s.approved(w, r, org, by.machine, change{action: actMachineRemove, subject: name}) {
				return false
			}
		default: // nobody to ask: say what does remove it
			how := "; run `cdrop leave` on " + name + " instead"
			if s.accounts() {
				how += ", or open the console (`cdrop web`): the first person in becomes the org's owner, and can remove it there"
			}
			writeError(w, sdk.StatusFor(perr), perr.Code, perr.Message+how)
			return false
		}
	}
	if err := s.store.Leave(org, name); err != nil {
		storeError(w, err)
		return false
	}
	s.disconnect(org, name, actor+" removed it")
	s.log.Info("machine removed", "org", org, "machine", name, "by", actor)
	s.record(r, org, Event{Event: evMachineRemoved, Actor: actor, Target: name, Detail: vouching})
	return true
}

// handleMachines lists the org's machines for `cdrop machines`.
func (s *Server) handleMachines(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	list, err := s.machinesFor(c.org, remover{machine: c.machine}, s.agents(c.org))
	if err != nil {
		storeError(w, err)
		return
	}
	if s.cloud.Enabled(c.org) {
		list = append(list, agentapi.MachineInfo{Name: "cloud", Online: true, Startable: !cloudName.MatchString(c.machine) && s.store.Owner(c.org, c.machine) != ""})
	}
	writeJSON(w, http.StatusOK, list)
}

// handleRemoveMachine removes another machine for `cdrop machines rm`.
func (s *Server) handleRemoveMachine(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &in) {
		return
	}
	if s.removeMachine(w, r, c.org, in.Name, remover{machine: c.machine}) {
		writeJSON(w, http.StatusOK, map[string]string{"removed": in.Name})
	}
}

// handleWebRemoveMachine removes a machine from the console, for a person or for the machine a session
// speaks for.
func (s *Server) handleWebRemoveMachine(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, role, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	if s.removeMachine(w, r, org, r.PathValue("name"), remover{user: c.user, role: role, machine: c.machine}) {
		w.WriteHeader(http.StatusNoContent)
	}
}

// goneReason is what a daemon is told when this server finds its machine is no longer in the org but
// did not handle the removal itself: who removed it, from the activity log.
func (s *Server) goneReason(org, name string) string {
	if !s.store.HasOrg(org) {
		return "the org was deleted"
	}
	var event, actor string
	err := s.store.db.QueryRow(`SELECT event, actor FROM audit WHERE org = ? AND target = ? AND event IN (?, ?)
		ORDER BY at DESC, id DESC LIMIT 1`, org, name, evMachineRemoved, evMachineLeft).Scan(&event, &actor)
	switch {
	case err != nil && !db.NoRows(err):
		s.log.Warn("activity log", "org", org, "err", err)
	case err == nil && event == evMachineRemoved:
		return actor + " removed it"
	case err == nil:
		return "it left the org"
	}
	return "it was removed from the org"
}

// closeReason fits a reason into a WebSocket close frame, which carries at most 123 bytes; a longer
// one would not be sent, and the daemon would not hear that it was removed.
func closeReason(reason string) string {
	const max = 123
	if len(reason) <= max {
		return reason
	}
	cut := max - len("…")
	for cut > 0 && !utf8.RuneStart(reason[cut]) {
		cut--
	}
	return reason[:cut] + "…"
}
