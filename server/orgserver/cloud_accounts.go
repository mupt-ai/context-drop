package orgserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/server/db"
)

type cloudAccount struct{ Token, Organization, Environment string }
type cloudStart struct{ Repo, Name, Prompt, Ref, Environment, RequestID string }
type cloudSession struct{ ID, URL, Status, Transcript string }
type cloudProvider interface {
	Validate(context.Context, cloudAccount) error
	Start(context.Context, cloudAccount, cloudStart) (cloudSession, error)
	Read(context.Context, cloudAccount, string) (cloudSession, error)
	Send(context.Context, cloudAccount, string, string) error
	Stop(context.Context, cloudAccount, string) error
}

var errCloudUnsupported = errors.New("this operation is unavailable for this cloud provider")
var errCloudDenied = errors.New("no access to this cloud account, agent or repository")
var cloudRepo = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,99}/[a-zA-Z0-9_.-]{1,100}$`)

const cloudSchema = `
CREATE TABLE IF NOT EXISTS cloud_accounts (
 org TEXT NOT NULL, user_id TEXT NOT NULL, provider TEXT NOT NULL,
 generation TEXT NOT NULL, secret TEXT NOT NULL,
 PRIMARY KEY (org,user_id,provider)
);
CREATE TABLE IF NOT EXISTS cloud_sessions (
 id TEXT PRIMARY KEY, org TEXT NOT NULL, user_id TEXT NOT NULL,
 provider TEXT NOT NULL, generation TEXT NOT NULL, starter TEXT NOT NULL,
 repo TEXT NOT NULL, title TEXT NOT NULL, started TEXT NOT NULL,
 request_id TEXT NOT NULL UNIQUE, remote TEXT NOT NULL DEFAULT '', status TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS cloud_owner ON cloud_sessions(org,user_id,generation);
`

type cloudConnection struct {
	Cloud        string   `json:"cloud"`
	Billing      string   `json:"billing"`
	Detail       string   `json:"detail"`
	Connected    bool     `json:"connected"`
	Organization string   `json:"organization"`
	Environment  string   `json:"environment"`
	Repos        []string `json:"repos"`
}

func cloudOptions() []cloudConnection {
	return []cloudConnection{
		{Cloud: "claude", Billing: "unavailable", Detail: "Context Drop hosting on E2B is unavailable. Claude subscriptions are not connected."},
		{Cloud: "codex", Billing: "unavailable", Detail: "Context Drop hosting on E2B is unavailable. ChatGPT subscriptions are not connected."},
		{Cloud: "devin", Billing: "subscription", Detail: "Uses your Devin account. Plan limits and overage charges may apply."},
	}
}

func (s *Server) provider(name string) cloudProvider {
	switch name {
	case "claude":
		return newClaudeCloud()
	case "codex":
		return newCodexCloud()
	case "devin":
		if s.devin != nil {
			return s.devin
		}
		return newDevinCloud()
	}
	return nil
}

type cloudGrant struct {
	Account    cloudAccount
	Repos      []string
	Generation string
}

func cloudPurpose(org, user, provider, generation string) []byte {
	b, _ := json.Marshal([]string{"cloud-account", org, user, provider, generation})
	return b
}

func (s *Store) cloudGrant(org, user, provider string) (g cloudGrant, err error) {
	var secret, generation string
	err = s.db.QueryRow(`SELECT generation,secret FROM cloud_accounts WHERE org=? AND user_id=? AND provider=?`, org, user, provider).Scan(&generation, &secret)
	if err != nil {
		return
	}
	plain, err := s.unseal(secret, cloudPurpose(org, user, provider, generation))
	if err != nil {
		return g, err
	}
	err = json.Unmarshal([]byte(plain), &g)
	if g.Generation != generation {
		return g, errCloudDenied
	}
	return
}

// Replacing a credential cuts off old session handles, even if the provider
// issues the same remote ID to a different account.
func clearCloud(tx *db.Tx, org, user, provider string) error {
	for _, table := range []string{"cloud_sessions", "cloud_accounts"} {
		if _, err := tx.Exec("DELETE FROM "+table+" WHERE org=? AND user_id=? AND (?='' OR provider=?)", org, user, provider, provider); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) saveCloud(org, user, since, provider string, g *cloudGrant) error {
	var secret string
	if g != nil {
		g.Generation = newID()
		b, err := json.Marshal(g)
		if err != nil {
			return err
		}
		secret, err = s.seal(string(b), cloudPurpose(org, user, provider, g.Generation))
		if err != nil {
			return err
		}
	}
	return s.inOrg(org, func(tx *db.Tx) error {
		var current string
		if err := tx.QueryRow("SELECT added_at FROM org_members WHERE org=? AND user_id=?", org, user).Scan(&current); err != nil || current != since {
			return errCloudDenied
		}
		if err := clearCloud(tx, org, user, provider); err != nil {
			return err
		}
		if g == nil {
			return nil
		}
		_, err := tx.Exec("INSERT INTO cloud_accounts(org,user_id,provider,generation,secret) VALUES(?,?,?,?,?)", org, user, provider, g.Generation, secret)
		return err
	})
}

func (s *Server) handleCloudAccounts(w http.ResponseWriter, r *http.Request, c webCaller) {
	if c.user == nil || c.key != nil {
		writeError(w, 403, "forbidden", "sign in as a person")
		return
	}
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	user := c.user.ID
	_, since, ok, err := (host{s: s}).Member(org, user)
	if err != nil || !ok {
		writeError(w, 403, "forbidden", "membership required")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		provider := r.URL.Query().Get("cloud")
		var grant *cloudGrant
		if r.Method == http.MethodPost {
			var in struct {
				Cloud, Token, Organization, Environment string
				Repos                                   []string
			}
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in) != nil || in.Cloud != "devin" || strings.TrimSpace(in.Token) == "" || len(in.Repos) == 0 {
				writeError(w, 400, "bad_request", "provide a supported account, personal token and repositories")
				return
			}
			provider = in.Cloud
			var repos []string
			for _, repo := range in.Repos {
				repo = strings.ToLower(strings.TrimSpace(repo))
				if !cloudRepo.MatchString(repo) || strings.HasSuffix(repo, "/.") || strings.HasSuffix(repo, "/..") {
					writeError(w, 400, "bad_request", "use owner/repo for each repository")
					return
				}
				if !slices.Contains(repos, repo) {
					repos = append(repos, repo)
				}
			}
			account := cloudAccount{strings.TrimSpace(in.Token), strings.TrimSpace(in.Organization), strings.TrimSpace(in.Environment)}
			p := s.provider(provider)
			err = p.Validate(r.Context(), account)
			if err != nil {
				writeError(w, 400, "bad_request", "could not verify the personal token and organization")
				return
			}
			grant = &cloudGrant{Account: account, Repos: repos}
		}
		if s.provider(provider) == nil {
			writeError(w, 400, "bad_request", "unknown cloud provider")
			return
		}
		if err := s.store.saveCloud(org, user, since, provider, grant); err != nil {
			writeError(w, 503, "unavailable", "could not save the encrypted connection")
			return
		}
	}
	options := cloudOptions()
	for i, o := range options {
		g, err := s.store.cloudGrant(org, user, o.Cloud)
		options[i].Repos = []string{}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			writeError(w, 503, "unavailable", "could not open cloud connection")
			return
		}
		options[i].Connected = true
		options[i].Organization = g.Account.Organization
		options[i].Environment = g.Account.Environment
		options[i].Repos = g.Repos
	}
	writeJSON(w, 200, map[string]any{"accounts": options})
}
