package orgserver

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/server/cloudagents"
)

func cloudID(id string) bool {
	return strings.HasPrefix(id, "cloud/cs-") && pool.ValidSessionID(strings.TrimPrefix(id, "cloud/"))
}

// Select the arm by field presence, including null and empty values. Go's
// struct decoder alone would accept mixed arms, aliases and duplicate keys.
func startFields(raw json.RawMessage) (map[string]string, error) {
	bad := errors.New("start_agent requires either machine and harness or cloud and repo, plus name and prompt")
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, e := d.Token(); e != nil || t != json.Delim('{') || !json.Valid(raw) {
		return nil, bad
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		k, e := d.Token()
		key, ok := k.(string)
		if e != nil || !ok || fields[key] != nil {
			return nil, bad
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, bad
		}
		fields[key] = v
	}
	allowed := []string{"machine", "harness", "name", "prompt", "cwd", "worktree", "session", "launcher", "launcher_args", "args"}
	var cloud map[string]string
	if fields["cloud"] != nil {
		allowed = []string{"cloud", "repo", "name", "prompt", "ref", "environment"}
		cloud = map[string]string{}
		if json.Unmarshal(raw, &cloud) != nil {
			return nil, bad
		}
	} else if fields["machine"] == nil || fields["harness"] == nil {
		return nil, bad
	}
	for k, v := range fields {
		// The local decoder treats null optional fields as omitted.
		if !slices.Contains(allowed, k) || cloud != nil && string(v) == "null" {
			return nil, bad
		}
	}
	return cloud, nil
}

type cloudAccess struct {
	org, user, starter string
	repos              []string
}

func (a cloudAccess) permits(repo string) bool {
	return a.user != "" && (a.starter == "" || slices.Contains(a.repos, hireapi.All) || slices.ContainsFunc(a.repos, func(r string) bool { return strings.EqualFold(repo, r) }))
}

func (s *Server) hireCloud(c Caller, tool string) cloudAccess {
	policy, ok := s.keeper().(interface {
		CloudRepos(string, string, string, string, string) []string
	})
	if !ok || c.ReplyTo == "" || c.Requester == "" || c.Turn == "" {
		return cloudAccess{}
	}
	return cloudAccess{c.Org, c.Requester, c.ReplyTo, policy.CloudRepos(c.Org, c.ReplyTo, c.Turn, c.Requester, tool)}
}

func (s *Server) startCloud(ctx context.Context, c Caller, in map[string]string) (string, error) {
	provider := in["cloud"]
	if s.provider(provider) == nil {
		return "", errors.New("cloud must be claude, codex or devin")
	}
	if provider != "devin" {
		return "", cloudagents.ErrUnsupported
	}
	req := cloudagents.StartRequest{Repo: strings.ToLower(in["repo"]), Name: in["name"], Prompt: in["prompt"], Ref: in["ref"], Environment: in["environment"]}
	if !cloudRepo.MatchString(req.Repo) || !pool.HasName(req.Name) || len(req.Name) > 256 || strings.ContainsAny(req.Name, "\r\n\x00") || checkText(req.Prompt) != nil {
		return "", errors.New("provide owner/repo, a short task name and a prompt")
	}
	if !c.Starts {
		return "", errCloudDenied
	}
	a := s.hireCloud(c, "start_agent")
	if !a.permits(req.Repo) {
		return "", errCloudDenied
	}
	g, err := s.store.cloudGrant(a.org, a.user, provider)
	if err != nil || !slices.Contains(g.Repos, req.Repo) {
		return "", errCloudDenied
	}
	req.Environment = cmp.Or(req.Environment, g.Account.Environment)
	if req.Ref != "" {
		return "", errors.New("Devin cannot pin a Git ref")
	}
	// Claim before contacting the provider. Even on a timeout the remote job
	// may exist. Never retry an ambiguous creation for this turn.
	b, _ := json.Marshal([]any{a.org, a.user, a.starter, c.Turn, provider, req})
	req.RequestID = hash(string(b))
	id := "cloud/cs-" + newID()[:8]
	res, err := s.store.db.Exec(`INSERT INTO cloud_sessions(id,org,user_id,starter,provider,generation,repo,title,started,request_id,status)
 SELECT ?,org,user_id,?,provider,generation,?,?,?,?, 'starting' FROM cloud_accounts WHERE org=? AND user_id=? AND provider=? AND generation=?
 ON CONFLICT(request_id) DO NOTHING`, id, a.starter, req.Repo, req.Name, now(), req.RequestID, a.org, a.user, provider, g.Generation)
	if err != nil {
		return "", errors.New("could not reserve cloud start")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", errors.New("could not verify cloud start")
	}
	if n == 0 {
		var state string
		if err := s.store.db.QueryRow("SELECT id,status FROM cloud_sessions WHERE request_id=? AND generation=?", req.RequestID, g.Generation).Scan(&id, &state); err != nil {
			return "", errCloudDenied
		}
		return id + " (" + state + "). This start was already requested.", nil
	}
	session, err := s.provider(provider).Start(ctx, g.Account, req)
	if err != nil || session.ID == "" {
		_, _ = s.store.db.Exec("UPDATE cloud_sessions SET status='unknown' WHERE id=? AND generation=?", id, g.Generation)
		return "", errors.New("cloud launch unconfirmed. Check the provider before starting again")
	}
	res, err = s.store.db.Exec("UPDATE cloud_sessions SET remote=?,status=? WHERE id=? AND generation=?", session.ID, session.Status, id, g.Generation)
	if err == nil {
		n, err = res.RowsAffected()
	}
	if err != nil || n != 1 {
		return "", errors.New("cloud agent started but could not be recorded. Check the provider")
	}
	return fmt.Sprintf("Started %s (%s). %s", id, session.Status, session.URL), nil
}

type cloudAgent struct {
	pool.Agent
	remote, generation string
}

func (s *Store) cloudAgents(a cloudAccess, id string) ([]cloudAgent, error) {
	if a.user == "" || a.starter != "" && len(a.repos) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT s.id,s.provider,s.title,s.repo,s.started,s.status,s.remote,s.generation
 FROM cloud_sessions s JOIN cloud_accounts c ON c.org=s.org AND c.user_id=s.user_id AND c.provider=s.provider AND c.generation=s.generation
 WHERE s.org=? AND s.user_id=? AND (?='' OR s.starter=?) AND (?='' OR s.id=?) ORDER BY s.started DESC`, a.org, a.user, a.starter, a.starter, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cloudAgent
	for rows.Next() {
		var x cloudAgent
		if err := rows.Scan(&x.ID, &x.Kind, &x.Name, &x.Cwd, &x.StartedAt, &x.Status, &x.remote, &x.generation); err != nil {
			return nil, err
		}
		x.Machine, x.Role, x.LastActive = "cloud", pool.RoleMain, x.StartedAt
		if a.permits(x.Cwd) {
			out = append(out, x)
		}
	}
	return out, rows.Err()
}

func cloudActive(status string) bool {
	return status == "working" || status == "idle" || status == "blocked"
}

func (s *Server) cloudAction(ctx context.Context, a cloudAccess, id, action, text string) (pool.ReadResult, error) {
	var out pool.ReadResult
	agents, err := s.store.cloudAgents(a, id)
	if err != nil || len(agents) != 1 || id == "" {
		return out, errCloudDenied
	}
	x := agents[0]
	g, err := s.store.cloudGrant(a.org, a.user, x.Kind)
	if err != nil || g.Generation != x.generation || !slices.Contains(g.Repos, x.Cwd) {
		return out, errCloudDenied
	}
	if x.remote == "" {
		return out, errors.New("cloud start is unconfirmed. Check the provider")
	}
	p := s.provider(x.Kind)
	switch action {
	case "read":
		var session cloudagents.Session
		session, err = p.Read(ctx, g.Account, x.remote)
		if session.ID != x.remote || err != nil {
			return out, errors.New("could not read cloud session")
		}
		if x.Status != "stopped" {
			x.Status = session.Status
		}
		out.Entries = []pool.Entry{{Type: "assistant", Text: session.Transcript}}
	case "send":
		if !cloudActive(x.Status) || checkText(text) != nil {
			return out, errors.New("send text to an active cloud agent")
		}
		err = p.Send(ctx, g.Account, x.remote, text)
		x.Status = "working"
	case "stop":
		if x.Status != "stopped" {
			err = p.Stop(ctx, g.Account, x.remote)
		}
		x.Status = "stopped"
	default:
		return out, cloudagents.ErrUnsupported
	}
	if err != nil {
		return out, errors.New("cloud operation unconfirmed. Check the provider")
	}
	// A stop can finish while a read or send is in flight. Keep its
	// terminal status and return the successful operation. A disconnected
	// account, in contrast, no longer owns a row for this generation.
	err = s.store.db.QueryRow(`UPDATE cloud_sessions
 SET status=CASE WHEN status='stopped' THEN status ELSE ? END
 WHERE id=? AND generation=? RETURNING status`, x.Status, id, x.generation).Scan(&x.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return out, errCloudDenied
	}
	if err != nil {
		return out, errors.New("could not record cloud status")
	}
	out.Agent = x.Agent
	return out, nil
}
