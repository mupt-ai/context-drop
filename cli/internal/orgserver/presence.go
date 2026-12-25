package orgserver

import (
	"database/sql"
	"encoding/json"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/pool"
)

// Presence is shared through the database, so any server can list an org's agents and find the server
// holding a machine's connection. Each server marks itself alive every heartbeat; a machine whose
// server stopped beating is offline.

// heartbeat is how often a server marks itself alive, and serverTTL how long until a silent server's
// machines count as offline.
const (
	heartbeat = 10 * time.Second
	serverTTL = 35 * time.Second
)

// Beat marks a server alive, with the build it runs.
func (s *Store) Beat(server, build string) error {
	_, err := s.db.Exec(`INSERT INTO servers (id, seen, build) VALUES (?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET seen = excluded.seen, build = excluded.build`, server, time.Now().UnixMilli(), build)
	return err
}

// Built records a build the first time a server of it starts, after every build already recorded: the
// order builds were deployed in, whatever each server's clock says and whenever it started.
func (s *Store) Built(build string) error {
	_, err := s.db.Exec(`INSERT INTO builds (build, seq) SELECT CAST(? AS TEXT), COALESCE(MAX(seq), 0) + 1 FROM builds WHERE true
		ON CONFLICT (build) DO NOTHING`, build)
	return err
}

// Outdated reports whether a server runs a build deployed before this one: a server a deploy is
// replacing. A server from before builds were recorded names none, which is before them all. A later
// server of an earlier build (the old revision replacing an instance of its own) is no newer for it,
// and a build that could not be recorded is not known to be older than any.
func (s *Store) Outdated(server, build string) bool {
	var theirs string
	if build == "" || s.db.QueryRow(`SELECT build FROM servers WHERE id = ?`, server).Scan(&theirs) != nil || theirs == build {
		return false
	}
	seq := func(build string) (n int64) {
		_ = s.db.QueryRow(`SELECT seq FROM builds WHERE build = ?`, build).Scan(&n)
		return n
	}
	mine, was := seq(build), seq(theirs)
	return mine > 0 && was < mine && (was > 0 || theirs == "")
}

// Take makes conn, held by server, a machine's connection in place of from, and reports whether it
// did: not when the machine's connection is no longer from.
func (s *Store) Take(org, machine, server, conn, from string) (bool, error) {
	res, err := s.db.Exec(`UPDATE presence SET server = ?, conn = ?, seen = ? WHERE org = ? AND machine = ? AND conn = ?`,
		server, conn, time.Now().UnixMilli(), org, machine, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Stopped forgets a server and marks its machines offline, for a clean shutdown.
func (s *Store) Stopped(server string) error {
	if _, err := s.db.Exec(`UPDATE presence SET server = '', conn = '' WHERE server = ?`, server); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM servers WHERE id = ?`, server)
	return err
}

// Connected records that a machine's connection conn is held by server. Its last agents are kept until
// it reports again.
func (s *Store) Connected(org, machine, server, conn string) error {
	_, err := s.db.Exec(`INSERT INTO presence VALUES (?, ?, ?, ?, '[]', ?)
		ON CONFLICT (org, machine) DO UPDATE SET server = excluded.server, conn = excluded.conn, seen = excluded.seen`,
		org, machine, server, conn, time.Now().UnixMilli())
	return err
}

// Claim records conn as a hosted machine's connection, held by server, unless another live server holds
// it: of two servers that find it free at once, one gets it and the other gets false. One that hosted both
// would give its worker two credentials, and the last written would lock the other server's worker out.
func (s *Store) Claim(org, machine, server, conn string) (bool, error) {
	res, err := s.db.Exec(`INSERT INTO presence VALUES (?, ?, ?, ?, '[]', ?)
		ON CONFLICT (org, machine) DO UPDATE SET server = excluded.server, conn = excluded.conn, seen = excluded.seen
		WHERE presence.conn = '' OR presence.server = excluded.server
			OR NOT EXISTS (SELECT 1 FROM servers v WHERE v.id = presence.server AND v.seen > ?)`,
		org, machine, server, conn, time.Now().UnixMilli(), time.Now().Add(-serverTTL).UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Reclaim records conn as a machine's connection only if no other connection is recorded, for a socket
// whose presence write failed. It never takes the row from a newer connection.
func (s *Store) Reclaim(org, machine, server, conn string) error {
	_, err := s.db.Exec(`INSERT INTO presence VALUES (?, ?, ?, ?, '[]', ?)
		ON CONFLICT (org, machine) DO UPDATE SET server = excluded.server, conn = excluded.conn, seen = excluded.seen
		WHERE presence.conn = ''`, org, machine, server, conn, time.Now().UnixMilli())
	return err
}

// Disconnected marks a machine offline, unless a newer connection has replaced conn.
func (s *Store) Disconnected(org, machine, conn string) error {
	_, err := s.db.Exec(`UPDATE presence SET server = '', conn = '' WHERE org = ? AND machine = ? AND conn = ?`, org, machine, conn)
	return err
}

// Forget drops a machine's presence, with the agents it last reported. A server still holding the
// machine finds its reports and its disconnection matching no row.
func (s *Store) Forget(org, machine string) error {
	_, err := s.db.Exec(`DELETE FROM presence WHERE org = ? AND machine = ?`, org, machine)
	return err
}

// Report replaces a machine's agents, for connection conn.
func (s *Store) Report(org, machine, conn string, agents []pool.Agent) error {
	raw, err := json.Marshal(agents)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE presence SET agents = ?, seen = ? WHERE org = ? AND machine = ? AND conn = ?`,
		string(raw), time.Now().UnixMilli(), org, machine, conn)
	return err
}

// Where returns the live server holding a machine's connection; found is false when none does.
func (s *Store) Where(org, machine string) (server string, found bool, err error) {
	err = s.db.QueryRow(`SELECT p.server FROM presence p JOIN servers v ON v.id = p.server
		WHERE p.org = ? AND p.machine = ? AND v.seen > ?`, org, machine, time.Now().Add(-serverTTL).UnixMilli()).Scan(&server)
	if db.NoRows(err) {
		return "", false, nil
	}
	return server, err == nil && server != "", err
}

// Holder returns the connection presence records for a machine, live or not.
func (s *Store) Holder(org, machine string) (conn string, found bool, err error) {
	err = s.db.QueryRow(`SELECT conn FROM presence WHERE org = ? AND machine = ?`, org, machine).Scan(&conn)
	if db.NoRows(err) {
		return "", false, nil
	}
	return conn, err == nil && conn != "", err
}

// Member reports whether a machine still belongs to the org.
func (s *Store) Member(org, machine string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM machines WHERE org = ? AND name = ?`, org, machine).Scan(&n)
	return n > 0, err
}

// Holding returns the IDs of the connections presence says server holds.
func (s *Store) Holding(server string) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT conn FROM presence WHERE server = ?`, server)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := map[string]bool{}
	for rows.Next() {
		var conn string
		if err := rows.Scan(&conn); err != nil {
			return nil, err
		}
		held[conn] = true
	}
	return held, rows.Err()
}

// Agents returns every agent the org's machines last reported; agents of a machine with no live
// connection are offline.
func (s *Store) Agents(org string) ([]pool.Agent, error) { return agentsOf(s.db, org) }

// querier is the database, or a transaction on it.
type querier interface {
	Query(q string, args ...any) (*sql.Rows, error)
}

func agentsOf(q querier, org string) ([]pool.Agent, error) {
	rows, err := q.Query(`SELECT p.agents, CASE WHEN v.seen > ? THEN 1 ELSE 0 END FROM presence p
		LEFT JOIN servers v ON v.id = p.server WHERE p.org = ?`, time.Now().Add(-serverTTL).UnixMilli(), org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pool.Agent
	for rows.Next() {
		var raw string
		var live int
		if err := rows.Scan(&raw, &live); err != nil {
			return nil, err
		}
		var list []pool.Agent
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			continue
		}
		for _, a := range list {
			if live == 0 {
				a.Status = pool.StatusOffline
			}
			out = append(out, a)
		}
	}
	return out, rows.Err()
}

// Sweep forgets servers silent for a day, old relay rows and webhook IDs, invites a week past expiry,
// activity older than 90 days, trend samples older than a week, who started agents a month ago, and expired dashboard sign-ins, machine approvals, and requests for an
// owner's approval.
func (s *Store) Sweep() error {
	now := time.Now()
	if _, err := s.db.Exec(`DELETE FROM servers WHERE seen < ?`, now.Add(-24*time.Hour).UnixMilli()); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM mod_instances WHERE seen < ?`, now.Add(-24*time.Hour).UnixMilli()); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM relay WHERE created < ?`, now.Add(-time.Hour).UnixMilli()); err != nil {
		return err
	}
	for _, table := range []string{"web_tokens", "user_sessions", "device_codes", "approvals", "revoked_mod_calls"} {
		if _, err := s.db.Exec(`DELETE FROM `+table+` WHERE expires < ?`, now.UnixMilli()); err != nil {
			return err
		}
	}
	// An invite is kept a while after it can no longer be used, so whoever tries it hears why.
	if _, err := s.db.Exec(`DELETE FROM invites WHERE expires < ?`, now.Add(-inviteKept).UnixMilli()); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM audit WHERE at < ?`, now.Add(-auditKept).UnixMilli()); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM trends WHERE at < ?`, now.Add(-trendKept).UnixMilli()); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM agent_starters WHERE at < ?`, now.Add(-starterKept).UnixMilli()); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM pending_starts WHERE at < ?`, now.Add(-pendingKept).UnixMilli()); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM api_sends WHERE at < ?`, now.Add(-apiSendKept).UnixMilli()); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM extension_once WHERE at < ?`, now.Add(-onceTTL).UnixMilli())
	return err
}
