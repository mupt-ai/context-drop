package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/server/cloudvm"
	"contextdrop.dev/context-drop/server/db"
	"github.com/google/uuid"
)

const cloudSchema = `
CREATE TABLE IF NOT EXISTS cloud_pi (
 machine TEXT PRIMARY KEY, org TEXT NOT NULL, owner_id TEXT NOT NULL,
 session_id TEXT NOT NULL, repo TEXT NOT NULL, model TEXT NOT NULL,
 deleting INTEGER NOT NULL DEFAULT 0
)`

// An existing physical machine named cloud keeps its routes.
func (s *Server) cloudEnabled(org string) bool {
	if s.cloud == nil {
		return false
	}
	exists, err := s.store.Member(org, "cloud")
	return err == nil && !exists
}

type cloudManager interface {
	Inspect(context.Context, string, func(context.Context, cloudvm.VM) error) error
	Run(context.Context, string, func(context.Context, cloudvm.VM) error) error
	Sweep(context.Context, time.Duration, func(string) bool) error
	Kill(context.Context, string) error
}
type cloudSession struct{ machine, org, user, session, repo, model string }

func (p cloudSession) id() string { return pool.MakeID(pool.Pi, p.session) }

var cloudName = regexp.MustCompile("^cloud-[0-9a-f]{20}$")
var cloudRepo = regexp.MustCompile("^[a-zA-Z0-9_-]+/[a-zA-Z0-9_-][a-zA-Z0-9._-]*$")

func (s *Server) cloudSession(machine string) (p cloudSession, err error) {
	p.machine = machine
	err = s.store.db.QueryRow("SELECT org,owner_id,session_id,repo,model FROM cloud_pi WHERE machine=? AND deleting=0", machine).Scan(&p.org, &p.user, &p.session, &p.repo, &p.model)
	return
}

func (s *Server) launchCloud(ctx context.Context, org, user, asker, reply string, in pool.StartRequest, repo, model string) (json.RawMessage, *pool.Error) {
	if !s.cloudEnabled(org) || s.PublicURL == "" {
		return nil, pool.Errorf("unavailable", "cloud machines are not configured")
	}
	if user == "" || s.store.Role(org, user) == "" || cloudName.MatchString(asker) {
		return nil, pool.Errorf("forbidden", "a current member must start a cloud agent")
	}
	if in.Kind != pool.Pi || strings.TrimSpace(in.Prompt) == "" || len(in.Prompt) > maxAPIText || repo != "" && !cloudRepo.MatchString(repo) || len(repo) > 200 || len(model) > 160 || strings.HasPrefix(model, "-") || in.Worktree != nil || in.Command != "" || in.Launcher != "" || len(in.Args) > 0 {
		return nil, pool.Errorf("bad_request", "cloud takes a Pi prompt and optional owner/repository and model")
	}
	// Check the grant before allocating any VM resources.
	creds, err := s.grantCloud(ctx, org, user, repo)
	if err != nil {
		return nil, pool.Errorf("forbidden", "no cloud grant is available for this member and repository")
	}
	p := cloudSession{"cloud-" + newID()[:20], org, user, uuid.NewString(), repo, model}
	err = s.store.db.InTx(ctx, func(tx *db.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{"INSERT INTO cloud_pi(machine,org,owner_id,session_id,repo,model) VALUES(?,?,?,?,?,?)", []any{p.machine, org, user, p.session, repo, model}},
			{"INSERT INTO machines(org,name,cred_hash,joined_at,added_by) VALUES(?,?,?,?,?)", []any{org, p.machine, hash(secret()), now(), user}},
			{"INSERT INTO machine_owners(org,machine,user_id) VALUES(?,?,?)", []any{org, p.machine, user}},
		} {
			if _, err := tx.Exec(q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, pool.Errorf("failed", "could not register cloud machine")
	}
	var raw json.RawMessage
	err = s.cloud.Run(ctx, p.machine, func(ctx context.Context, vm cloudvm.VM) error {
		if err := s.bootPi(ctx, p, vm, false, creds); err != nil {
			return err
		}
		in.Machine = p.machine
		in.Dir = "/workspace/repo"
		in.Trust = true
		in.StartOptions = pool.StartOptions{In: "tmux", Args: []string{"--session-id", p.session, "--no-approve"}}

		in.Prompt += "\n\nKeep a live plan in /workspace/plan.md and save browser screenshots to /workspace/browser.png. For code changes open a pull request and follow CI until green. Use ask_owner if a decision is required. Never merge or deploy."
		var perr *pool.Error
		raw, perr = s.startDaemon(ctx, org, asker, reply, user, &pool.Origin{Owner: user, SameOwner: true}, in, nil)
		if perr != nil {
			return perr
		}
		var res pool.StartResult
		if json.Unmarshal(raw, &res) != nil || res.ID != p.machine+"/"+p.id() {
			return errors.New("unexpected Pi identity")
		}
		return nil
	})
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if e := s.killPi(cleanup, org, p.machine); e != nil {
			s.log.Warn("cloud cleanup pending", "machine", p.machine)
		}
		return nil, pool.Errorf("failed", "cloud Pi could not start; check provider, credentials and guest readiness")
	}
	return raw, nil
}

func (s *Server) bootPi(ctx context.Context, p cloudSession, vm cloudvm.VM, resume bool, creds map[string]any) error {
	if s.store.Role(p.org, p.user) == "" || !s.store.Owns(p.org, p.user, p.machine) {
		return errors.New("cloud access revoked")
	}

	token := "cdm_" + secret()
	input, err := json.Marshal(map[string]any{"machine": p.machine, "org": p.org, "server": s.PublicURL, "token": token, "repo": p.repo, "model": p.model, "session_id": p.session, "resume": resume, "credentials": creds})
	if err != nil {
		return err
	}
	res, err := s.store.db.Exec("UPDATE machines SET cred_hash=? WHERE org=? AND name=?", hash(token), p.org, p.machine)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("cloud machine removed")
	}
	if resume {
		s.disconnect(p.org, p.machine, "refreshing guest membership")
		if _, err = s.store.db.Exec("UPDATE presence SET server='',conn='' WHERE org=? AND machine=?", p.org, p.machine); err != nil {
			return err
		}
	}
	if _, err = vm.Exec(ctx, []string{"/usr/local/bin/cdrop-guest"}, input); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		if _, ok, _ := s.store.Where(p.org, p.machine); ok {
			if !resume {
				return nil
			}
			for _, a := range s.agents(p.org) {
				if a.ID == p.machine+"/"+p.id() && a.Status != pool.StatusOffline {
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

func (s *Server) killPi(ctx context.Context, org, machine string) error {
	if s.cloud == nil {
		return errors.New("cloud unavailable")
	}
	res, err := s.store.db.Exec("UPDATE cloud_pi SET deleting=1 WHERE org=? AND machine=?", org, machine)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrNotFound
	}
	if err := s.cloud.Kill(ctx, machine); err != nil {
		return err
	}
	if err := s.store.Leave(org, machine); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	s.disconnect(org, machine, "cloud agent deleted")
	_, err = s.store.db.Exec("DELETE FROM cloud_pi WHERE org=? AND machine=?", org, machine)
	return err
}

func (s *Server) cloudLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		rows, err := s.store.db.Query(`SELECT p.org,p.machine FROM cloud_pi p WHERE deleting=1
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
		err = s.cloud.Sweep(ctx, 15*time.Minute, func(machine string) bool {
			p, err := s.cloudSession(machine)
			if err != nil {
				return false
			}
			for _, a := range s.agents(p.org) {
				if a.ID == machine+"/"+p.id() {
					return a.Status == pool.StatusIdle || a.Status == pool.StatusOffline
				}
			}
			return false
		})
		if err != nil {
			s.log.Warn("cloud sweep failed")
		}
	}
}

func (s *Server) cloudCall(ctx context.Context, timeout time.Duration, org, name, method string, input any) (json.RawMessage, *pool.Error) {
	p, err := s.cloudSession(name)
	if err != nil || p.org != org || s.cloud == nil {
		return nil, pool.Errorf("offline", "cloud agent unavailable")
	}
	switch method {
	case pool.CallStart, pool.CallHireStart:
		return nil, pool.Errorf("forbidden", "start another agent on cloud instead")
	case pool.CallStop, pool.CallHireStop:
		stop, ok := input.(pool.LocalStop)
		if !ok || stop.Origin == nil || !stop.Origin.SameOwner || stop.Origin.Owner != p.user || stop.ID != p.id() {
			return nil, pool.Errorf("forbidden", "only the owner can delete a cloud agent")
		}
		if !stop.Force {
			return nil, pool.Errorf("busy", "force is required to permanently delete the VM and workspace")
		}
		if err := s.killPi(ctx, org, name); err != nil {
			return nil, pool.Errorf("failed", "cloud deletion pending")
		}
		raw, _ := json.Marshal(pool.StopResult{Stopped: true})
		return raw, nil
	case "send", "ask":
		if s.store.Role(org, p.user) == "" || !s.store.Owns(org, p.user, name) {
			return nil, pool.Errorf("forbidden", "cloud owner access revoked")
		}
		err = s.cloud.Run(ctx, name, func(ctx context.Context, vm cloudvm.VM) error {
			if _, ok, _ := s.store.Where(org, name); !ok || vm.Fresh() {
				creds, err := s.grantCloud(ctx, p.org, p.user, p.repo)
				if err != nil {
					return err
				}
				return s.bootPi(ctx, p, vm, true, creds)
			}
			return nil
		})
		if err != nil {
			return nil, pool.Errorf("offline", "cloud agent could not wake")
		}
	}
	return s.callDaemon(ctx, timeout, org, name, method, input)
}
