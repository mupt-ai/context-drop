// Package cloud manages dedicated Pi machines behind the shared agent APIs.
package cloud

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"contextdrop.dev/context-drop/cloud/vm"
	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/services/server/db"
	"github.com/google/uuid"
)

// Store is the existing org membership and presence store.
type Store interface {
	DB() *db.DB
	Role(string, string) string
	Owns(string, string, string) bool
	Where(string, string) (string, bool, error)
	Member(string, string) (bool, error)
	Leave(string, string) error
}
type Service struct {
	Store      Store
	Manager    Manager
	Log        *slog.Logger
	PublicURL  func() string
	Agents     func(string) []agentapi.Agent
	Disconnect func(string, string, string)
	Start      func(context.Context, string, string, string, string, *agentapi.Origin, agentapi.StartRequest, *agentapi.AuthorizedHireStart) (json.RawMessage, *agentapi.Error)
	Call       func(context.Context, time.Duration, string, string, string, any) (json.RawMessage, *agentapi.Error)
	Grant      func(context.Context, string, string, string) (map[string]any, error)
	Hash       func(string) string
	NotFound   error
	MaxText    int
}
type key struct{ org, name string }

const Schema = `
CREATE TABLE IF NOT EXISTS cloud_e2b (
 machine TEXT PRIMARY KEY, revision TEXT NOT NULL, state TEXT NOT NULL,
 sandbox TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS cloud_pi (
 machine TEXT PRIMARY KEY, org TEXT NOT NULL, owner_id TEXT NOT NULL,
 session_id TEXT NOT NULL, repo TEXT NOT NULL, model TEXT NOT NULL,
 deleting INTEGER NOT NULL DEFAULT 0
)`

// An existing physical machine named cloud keeps its routes.
func (s *Service) Enabled(org string) bool {
	if s.Manager == nil {
		return false
	}
	exists, err := s.Store.Member(org, "cloud")
	return err == nil && !exists
}

type Manager interface {
	Inspect(context.Context, string, func(context.Context, cloudvm.VM) error) error
	Run(context.Context, string, func(context.Context, cloudvm.VM) error) error
	Sweep(context.Context, time.Duration, func(string) bool) error
	Kill(context.Context, string) error
}
type cloudSession struct{ machine, org, user, session, repo, model string }

func (p cloudSession) id() string { return agentapi.MakeID(agentapi.Pi, p.session) }

var MachineName = regexp.MustCompile("^cloud-[0-9a-f]{20}$")
var cloudRepo = regexp.MustCompile("^[a-zA-Z0-9_-]+/[a-zA-Z0-9_-][a-zA-Z0-9._-]*$")

func (s *Service) cloudSession(machine string) (p cloudSession, err error) {
	p.machine = machine
	err = s.Store.DB().QueryRow("SELECT org,owner_id,session_id,repo,model FROM cloud_pi WHERE machine=? AND deleting=0", machine).Scan(&p.org, &p.user, &p.session, &p.repo, &p.model)
	return
}

func (s *Service) Launch(ctx context.Context, org, user, asker, reply string, in agentapi.StartRequest, repo, model string) (json.RawMessage, *agentapi.Error) {
	if !s.Enabled(org) || s.PublicURL() == "" {
		return nil, agentapi.Errorf("unavailable", "cloud machines are not configured")
	}
	if user == "" || s.Store.Role(org, user) == "" || MachineName.MatchString(asker) {
		return nil, agentapi.Errorf("forbidden", "a current member must start a cloud agent")
	}
	if in.Kind != agentapi.Pi || strings.TrimSpace(in.Prompt) == "" || len(in.Prompt) > s.MaxText || repo != "" && !cloudRepo.MatchString(repo) || len(repo) > 200 || len(model) > 160 || strings.HasPrefix(model, "-") || in.Worktree != nil || in.Command != "" || in.Launcher != "" || len(in.Args) > 0 {
		return nil, agentapi.Errorf("bad_request", "cloud takes a Pi prompt and optional owner/repository and model")
	}
	// Check the grant before allocating any VM resources.
	creds, err := s.Grant(ctx, org, user, repo)
	if err != nil {
		return nil, agentapi.Errorf("forbidden", "no cloud grant is available for this member and repository")
	}
	p := cloudSession{"cloud-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20], org, user, uuid.NewString(), repo, model}
	err = s.Store.DB().InTx(ctx, func(tx *db.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{"INSERT INTO cloud_pi(machine,org,owner_id,session_id,repo,model) VALUES(?,?,?,?,?,?)", []any{p.machine, org, user, p.session, repo, model}},
			{"INSERT INTO machines(org,name,cred_hash,joined_at,added_by) VALUES(?,?,?,?,?)", []any{org, p.machine, s.Hash(rand.Text()), time.Now().UTC().Format(time.RFC3339Nano), user}},
			{"INSERT INTO machine_owners(org,machine,user_id) VALUES(?,?,?)", []any{org, p.machine, user}},
		} {
			if _, err := tx.Exec(q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, agentapi.Errorf("failed", "could not register cloud machine")
	}
	var raw json.RawMessage
	err = s.Manager.Run(ctx, p.machine, func(ctx context.Context, vm cloudvm.VM) error {
		if err := s.bootPi(ctx, p, vm, false, creds); err != nil {
			return err
		}
		in.Machine = p.machine
		in.Dir = "/workspace/repo"
		in.Trust = true
		in.StartOptions = agentapi.StartOptions{In: "tmux", Args: []string{"--session-id", p.session, "--no-approve"}}

		in.Prompt += "\n\nKeep a live plan in /workspace/plan.md and save browser screenshots to /workspace/browser.png. For code changes open a pull request and follow CI until green. Use ask_owner if a decision is required. Never merge or deploy."
		var perr *agentapi.Error
		raw, perr = s.Start(ctx, org, asker, reply, user, &agentapi.Origin{Owner: user, SameOwner: true}, in, nil)
		if perr != nil {
			return perr
		}
		var res agentapi.StartResult
		if json.Unmarshal(raw, &res) != nil || res.ID != p.machine+"/"+p.id() {
			return errors.New("unexpected Pi identity")
		}
		return nil
	})
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if e := s.killPi(cleanup, org, p.machine); e != nil {
			s.Log.Warn("cloud cleanup pending", "machine", p.machine)
		}
		return nil, agentapi.Errorf("failed", "cloud Pi could not start; check provider, credentials and guest readiness")
	}
	return raw, nil
}

func (s *Service) bootPi(ctx context.Context, p cloudSession, vm cloudvm.VM, resume bool, creds map[string]any) error {
	if s.Store.Role(p.org, p.user) == "" || !s.Store.Owns(p.org, p.user, p.machine) {
		return errors.New("cloud access revoked")
	}

	token := "cdm_" + rand.Text()
	input, err := json.Marshal(map[string]any{"machine": p.machine, "org": p.org, "server": s.PublicURL(), "token": token, "repo": p.repo, "model": p.model, "session_id": p.session, "resume": resume, "credentials": creds})
	if err != nil {
		return err
	}
	res, err := s.Store.DB().Exec("UPDATE machines SET cred_hash=? WHERE org=? AND name=?", s.Hash(token), p.org, p.machine)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("cloud machine removed")
	}
	if resume {
		s.Disconnect(p.org, p.machine, "refreshing guest membership")
		if _, err = s.Store.DB().Exec("UPDATE presence SET server='',conn='' WHERE org=? AND machine=?", p.org, p.machine); err != nil {
			return err
		}
	}
	if _, err = vm.Exec(ctx, []string{"/usr/local/bin/cdrop-guest"}, input); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		if _, ok, _ := s.Store.Where(p.org, p.machine); ok {
			if !resume {
				return nil
			}
			for _, a := range s.Agents(p.org) {
				if a.ID == p.machine+"/"+p.id() && a.Status != agentapi.StatusOffline {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (s *Service) killPi(ctx context.Context, org, machine string) error {
	if s.Manager == nil {
		return errors.New("cloud unavailable")
	}
	res, err := s.Store.DB().Exec("UPDATE cloud_pi SET deleting=1 WHERE org=? AND machine=?", org, machine)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return s.NotFound
	}
	if err := s.Manager.Kill(ctx, machine); err != nil {
		return err
	}
	if err := s.Store.Leave(org, machine); err != nil && !errors.Is(err, s.NotFound) {
		return err
	}
	s.Disconnect(org, machine, "cloud agent deleted")
	_, err = s.Store.DB().Exec("DELETE FROM cloud_pi WHERE org=? AND machine=?", org, machine)
	return err
}

func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		rows, err := s.Store.DB().Query(`SELECT p.org,p.machine FROM cloud_pi p WHERE deleting=1
 OR NOT EXISTS (SELECT 1 FROM machine_owners m WHERE m.org=p.org AND m.machine=p.machine AND m.user_id=p.owner_id)
 OR NOT EXISTS (SELECT 1 FROM org_members u WHERE u.org=p.org AND u.user_id=p.owner_id)`)
		if err == nil {
			var pending []key
			for rows.Next() {
				var k key
				if rows.Scan(&k.org, &k.name) == nil {
					pending = append(pending, k)
				}
			}
			rows.Close()
			for _, k := range pending {
				_ = s.killPi(ctx, k.org, k.name)
			}
		}
		err = s.Manager.Sweep(ctx, 15*time.Minute, func(machine string) bool {
			p, err := s.cloudSession(machine)
			if err != nil {
				return false
			}
			for _, a := range s.Agents(p.org) {
				if a.ID == machine+"/"+p.id() {
					return a.Status == agentapi.StatusIdle || a.Status == agentapi.StatusOffline
				}
			}
			return false
		})
		if err != nil {
			s.Log.Warn("cloud sweep failed")
		}
	}
}

func (s *Service) Route(ctx context.Context, timeout time.Duration, org, name, method string, input any) (json.RawMessage, *agentapi.Error) {
	p, err := s.cloudSession(name)
	if err != nil || p.org != org || s.Manager == nil {
		return nil, agentapi.Errorf("offline", "cloud agent unavailable")
	}
	switch method {
	case agentapi.CallStart, agentapi.CallHireStart:
		return nil, agentapi.Errorf("forbidden", "start another agent on cloud instead")
	case agentapi.CallStop, agentapi.CallHireStop:
		stop, ok := input.(agentapi.LocalStop)
		if !ok || stop.Origin == nil || !stop.Origin.SameOwner || stop.Origin.Owner != p.user || stop.ID != p.id() {
			return nil, agentapi.Errorf("forbidden", "only the owner can delete a cloud agent")
		}
		if !stop.Force {
			return nil, agentapi.Errorf("busy", "force is required to permanently delete the VM and workspace")
		}
		if err := s.killPi(ctx, org, name); err != nil {
			return nil, agentapi.Errorf("failed", "cloud deletion pending")
		}
		raw, _ := json.Marshal(agentapi.StopResult{Stopped: true})
		return raw, nil
	case "send", "ask":
		if s.Store.Role(org, p.user) == "" || !s.Store.Owns(org, p.user, name) {
			return nil, agentapi.Errorf("forbidden", "cloud owner access revoked")
		}
		err = s.Manager.Run(ctx, name, func(ctx context.Context, vm cloudvm.VM) error {
			if _, ok, _ := s.Store.Where(org, name); !ok || vm.Fresh() {
				creds, err := s.Grant(ctx, p.org, p.user, p.repo)
				if err != nil {
					return err
				}
				return s.bootPi(ctx, p, vm, true, creds)
			}
			return nil
		})
		if err != nil {
			return nil, agentapi.Errorf("offline", "cloud agent could not wake")
		}
	}
	return s.Call(ctx, timeout, org, name, method, input)
}
