package orgserver

import (
	"context"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/pool"
)

func (h host) ConsoleBase() string {
	return strings.TrimRight(firstOf(h.s.ConsoleURL, h.s.PublicURL), "/")
}

func (h host) MachineAccessTargets(org string) ([]corehost.MachineAccessTarget, error) {
	return h.s.store.machineAccessTargets(org)
}

func machineAccessID(name, joined string) string { return hash(name + "\n" + joined) }

func scanMachineAccess(row interface{ Scan(...any) error }) (t corehost.MachineAccessTarget, err error) {
	var joined string
	err = row.Scan(&t.Name, &joined, &t.Owner, &t.OwnerName, &t.OwnerSince, &t.CredentialHash)
	if err == nil {
		t.ID = machineAccessID(t.Name, joined)
	}
	return t, err
}

const machineAccessSelect = `SELECT m.name, m.joined_at, COALESCE(p.user_id, ''), COALESCE(u.name, ''), COALESCE(p.added_at, ''), m.cred_hash
	FROM machines m LEFT JOIN machine_owners o ON o.org=m.org AND o.machine=m.name
	LEFT JOIN org_members p ON p.org=m.org AND p.user_id=o.user_id LEFT JOIN users u ON u.id=p.user_id WHERE m.org=?`

func (s *Store) machineAccessTargets(org string) ([]corehost.MachineAccessTarget, error) {
	rows, err := s.db.Query(machineAccessSelect+` ORDER BY m.name`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []corehost.MachineAccessTarget{}
	for rows.Next() {
		t, err := scanMachineAccess(rows)
		if err != nil {
			return nil, err
		}
		if !pool.IsAgentMachine(t.Name) {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

func (h host) UpdateMachineAccess(ctx context.Context, name, org string, v any, fn func(corehost.CheckMachineAccess) error) error {
	return h.s.store.updateExtension(ctx, name, org, v, func(tx *db.Tx) error {
		return fn(func(machine string, people ...string) (t corehost.MachineAccessTarget, members map[string]corehost.AccessMember, err error) {
			members = make(map[string]corehost.AccessMember, len(people))
			// Membership removal locks membership before disowning machines. Use the same order.
			people = slices.Clone(people)
			slices.Sort(people)
			for _, id := range slices.Compact(people) {
				if id == "" {
					continue
				}
				var role, since string
				err = tx.QueryRow(`SELECT role, added_at FROM org_members WHERE org=? AND user_id=?`+tx.ForUpdate(), org, id).Scan(&role, &since)
				if db.NoRows(err) {
					continue
				}
				if err != nil {
					return t, nil, err
				}
				members[id] = corehost.AccessMember{Owner: role == roleOwner, Since: since}
			}
			var joined string
			err = tx.QueryRow(`SELECT joined_at FROM machines WHERE org=? AND name=?`+tx.ForUpdate(), org, machine).Scan(&joined)
			if db.NoRows(err) {
				return t, members, nil
			}
			if err != nil {
				return t, nil, err
			}
			var owner string
			err = tx.QueryRow(`SELECT user_id FROM machine_owners WHERE org=? AND machine=?`+tx.ForUpdate(), org, machine).Scan(&owner)
			if err != nil && !db.NoRows(err) {
				return t, nil, err
			}
			t = corehost.MachineAccessTarget{ID: machineAccessID(machine, joined), Name: machine, Owner: owner, OwnerSince: members[owner].Since}
			return t, members, nil
		})
	})
}

// hirePolicy is resolved from the live hire, machine instance and owner rather than from a worker's
// tool inputs or the copy of the caller saved with a per-start approval.
func (s *Server) hirePolicy(c Caller, machine string) corehost.MachineAccess {
	if c.hire() == "" || pool.IsAgentMachine(machine) {
		return corehost.MachineAccess{}
	}
	for _, ext := range s.Extensions {
		if grants, ok := ext.(interface {
			MachineAccess(string, string, corehost.MachineAccessTarget) (corehost.MachineAccess, error)
		}); ok {
			t, err := scanMachineAccess(s.store.db.QueryRow(machineAccessSelect+` AND m.name=?`, c.Org, machine))
			if db.NoRows(err) {
				t.Name, err = machine, nil
			}
			if err == nil {
				if policy, err := grants.MachineAccess(c.Org, c.ReplyTo, t); err == nil {
					return policy
				}
			}
			return corehost.MachineAccess{ID: "unavailable"} // fail closed, even for a legacy grant
		}
	}
	return corehost.MachineAccess{}
}

func (s *Server) hireStarter(c Caller, machine string, given func(string) bool, p corehost.MachineAccess) (string, error) {
	if p.ID == "" {
		return s.starter(c, machine, given)
	}
	if !c.Starts || p.Start == nil {
		return "", pool.Errorf("forbidden", "%s does not have approved start access on %s; request it in Hire Settings", c.Name, machine)
	}
	return c.hire(), nil
}
