package orgserver

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"contextdrop.dev/context-drop/legacy/services/server/db"
	"contextdrop.dev/context-drop/legacy/services/server/mcpremote"
)

const mcpServersSchema = `
CREATE TABLE IF NOT EXISTS org_mcp_servers (
	org TEXT NOT NULL,
	name TEXT NOT NULL,
	url TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	auth_kind TEXT NOT NULL,
	auth_sealed TEXT NOT NULL DEFAULT '',
	connected BIGINT NOT NULL DEFAULT 0,
	problem TEXT NOT NULL DEFAULT '',
	tools TEXT NOT NULL DEFAULT '[]',
	tools_hash TEXT NOT NULL DEFAULT '',
	listed_at BIGINT NOT NULL DEFAULT 0,
	machines BIGINT NOT NULL DEFAULT 0,
	connected_by TEXT NOT NULL DEFAULT '',
	connected_at BIGINT NOT NULL DEFAULT 0,
	added_by TEXT NOT NULL DEFAULT '',
	added_at BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (org, name)
)`

// How a server's calls are signed in.
const (
	mcpNone   = "none"
	mcpHeader = "header"
	mcpOAuth  = "oauth"
)

// mcpRow is an org's MCP server as it is kept, without its tools. Two that are equal are the same server
// in the same state.
type mcpRow struct {
	Org, Name, URL, Title string
	AuthKind, AuthSealed  string
	Connected             bool
	// Problem is why it stopped being connected, or why its tools could not be listed again.
	Problem   string
	ToolsHash string
	ListedAt  int64 // Unix milliseconds
	Machines  bool
	// ConnectedBy is who signed in, as whom its calls are made; empty for a key.
	ConnectedBy string
	ConnectedAt int64
	AddedBy     string
	AddedAt     int64
}

// mcpAuth is what auth_sealed holds.
type mcpAuth struct {
	Header mcpremote.Auth  `json:"header,omitzero"`
	OAuth  mcpremote.OAuth `json:"oauth,omitzero"`
	// Pending is a sign-in that was started and not finished; the one before it goes on working.
	Pending mcpremote.OAuth `json:"pending,omitzero"`
	Token   mcpremote.Token `json:"token,omitzero"`
}

const mcpColumns = `org, name, url, title, auth_kind, auth_sealed, connected, problem, tools_hash, listed_at, machines, connected_by, connected_at, added_by, added_at`

func scanMCP(row interface{ Scan(...any) error }) (m mcpRow, err error) {
	var connected, machines int64
	err = row.Scan(&m.Org, &m.Name, &m.URL, &m.Title, &m.AuthKind, &m.AuthSealed, &connected, &m.Problem, &m.ToolsHash, &m.ListedAt,
		&machines, &m.ConnectedBy, &m.ConnectedAt, &m.AddedBy, &m.AddedAt)
	m.Connected, m.Machines = connected != 0, machines != 0
	return m, err
}

func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// mcpPurpose ties a sealed credential to the one server it is for.
func mcpPurpose(m mcpRow) []byte {
	return []byte("context-drop/mcp/v1\n" + m.Org + "\n" + m.Name + "\n" + m.URL)
}

func (s *Store) sealMCP(m mcpRow, a mcpAuth) (string, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	if string(raw) == "{}" {
		return "", nil
	}
	return s.seal(string(raw), mcpPurpose(m))
}

func (s *Store) unsealMCP(m mcpRow) (a mcpAuth, err error) {
	if m.AuthSealed == "" {
		return a, nil
	}
	raw, err := s.unseal(m.AuthSealed, mcpPurpose(m))
	if err != nil {
		return a, err
	}
	return a, json.Unmarshal([]byte(raw), &a)
}

// derive makes a value only this server's key gives, for a purpose.
func (s *Store) derive(purpose, of string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := hmac.New(sha256.New, s.sealKey)
	h.Write([]byte(purpose + "\n" + of))
	return hex.EncodeToString(h.Sum(nil))
}

func marshalTools(tools []mcpremote.Tool) (raw, sum string) {
	if tools == nil {
		tools = []mcpremote.Tool{}
	}
	b, _ := json.Marshal(tools)
	return string(b), hash(string(b))
}

// AddMCP stores a new server, or returns false when the org has one by its name.
func (s *Store) AddMCP(m mcpRow, a mcpAuth, tools []mcpremote.Tool) (bool, error) {
	var err error
	if m.AuthSealed, err = s.sealMCP(m, a); err != nil {
		return false, err
	}
	raw, sum := marshalTools(tools)
	res, err := s.db.Exec(`INSERT INTO org_mcp_servers (`+mcpColumns+`, tools) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (org, name) DO NOTHING`,
		m.Org, m.Name, m.URL, m.Title, m.AuthKind, m.AuthSealed, flag(m.Connected), m.Problem, sum, m.ListedAt, flag(m.Machines), m.ConnectedBy, m.ConnectedAt, m.AddedBy, m.AddedAt, raw)
	if err != nil {
		return false, err
	}
	s.changed.Store(true)
	n, err := res.RowsAffected()
	return n > 0, err
}

// ChangeMCP changes a server in one transaction that holds its row, so two servers never spend one
// refresh token. fn may return new tools; an error leaves everything as it was.
func (s *Store) ChangeMCP(ctx context.Context, org, name string, fn func(m *mcpRow, a *mcpAuth) (tools *[]mcpremote.Tool, err error)) error {
	err := s.db.InTx(ctx, func(tx *db.Tx) error {
		m, err := scanMCP(tx.QueryRow(`SELECT `+mcpColumns+` FROM org_mcp_servers WHERE org = ? AND name = ?`+tx.ForUpdate(), org, name))
		if err != nil {
			return err
		}
		a, err := s.unsealMCP(m)
		if err != nil {
			return err
		}
		was, _ := json.Marshal(a)
		tools, err := fn(&m, &a)
		if err != nil {
			return err
		}
		if now, _ := json.Marshal(a); string(now) != string(was) {
			if m.AuthSealed, err = s.sealMCP(m, a); err != nil {
				return err
			}
		}
		if tools != nil {
			var raw string
			raw, m.ToolsHash = marshalTools(*tools)
			if _, err := tx.Exec(`UPDATE org_mcp_servers SET tools = ? WHERE org = ? AND name = ?`, raw, org, name); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`UPDATE org_mcp_servers SET title = ?, auth_sealed = ?, connected = ?, problem = ?, tools_hash = ?, listed_at = ?, machines = ?, connected_by = ?, connected_at = ?
			WHERE org = ? AND name = ?`, m.Title, m.AuthSealed, flag(m.Connected), m.Problem, m.ToolsHash, m.ListedAt, flag(m.Machines), m.ConnectedBy, m.ConnectedAt, org, name)
		return err
	})
	if err == nil {
		s.changed.Store(true)
	}
	return err
}

// MCPServers returns an org's servers, without their tools.
func (s *Store) MCPServers(org string) ([]mcpRow, error) {
	rows, err := s.db.Query(`SELECT `+mcpColumns+` FROM org_mcp_servers WHERE org = ? ORDER BY name`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mcpRow
	for rows.Next() {
		m, err := scanMCP(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MCPTools returns a server's tools as last listed, and their hash.
func (s *Store) MCPTools(org, name string) (tools []mcpremote.Tool, sum string, err error) {
	var raw string
	if err := s.db.QueryRow(`SELECT tools, tools_hash FROM org_mcp_servers WHERE org = ? AND name = ?`, org, name).Scan(&raw, &sum); err != nil {
		return nil, "", err
	}
	return tools, sum, json.Unmarshal([]byte(raw), &tools)
}

// DeleteMCP forgets a server.
func (s *Store) DeleteMCP(org, name string) error {
	_, err := s.db.Exec(`DELETE FROM org_mcp_servers WHERE org = ? AND name = ?`, org, name)
	if err == nil {
		s.changed.Store(true)
	}
	return err
}
