// Package devin connects the org server directly to Devin Cloud.
package devin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

func init() {
	extensionapi.Register("devin", func(context.Context, extensionapi.BuildContext) (extensionapi.Extension, error) {
		return &Ext{base: "https://api.devin.ai"}, nil
	})
}

type Ext struct {
	host extensionapi.Host
	base string
}

var _ extensionapi.CloudProvider = (*Ext)(nil)

func (*Ext) Manifest() extensionapi.Manifest {
	return extensionapi.Manifest{Name: "devin", Title: "Devin Cloud"}
}

func (*Ext) Name() string { return "devin" }

func (*Ext) Owns(string) bool { return false }

func (*Ext) Send(context.Context, extensionapi.Caller, string, string, string, string) (extensionapi.SendResult, *extensionapi.Error) {
	return extensionapi.SendResult{}, extensionapi.Errorf("unsupported", "send to a cloud session ID")
}

func (e *Ext) Register(_ *http.ServeMux, h extensionapi.Host) error { e.host = h; return nil }

const promptLimit = 10
const acuLimit = 5

var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var errMissing = extensionapi.ErrCloudNotFound

type tracked struct {
	Actor, Remote string
	Agent         extensionapi.CloudAgent
}

type state struct {
	OrgID, Sealed, Month string
	Used                 int
	Sessions             map[string]tracked
}

func (e *Ext) load(org string) (state, error) {
	var s state
	_, err := e.host.Get(e.Name(), org, &s)
	return s, err
}

func (e *Ext) change(ctx context.Context, org string, fn func(*state) error) error {
	var s state
	return e.host.Update(ctx, e.Name(), org, &s, func() error { return fn(&s) })
}

func (e *Ext) Summary(_ context.Context, org string) extensionapi.Summary {
	s, _ := e.load(org)
	v := extensionapi.Summary{Title: "Devin Cloud", Connected: s.Sealed != "", Detail: fmt.Sprintf("Paid cloud agents for org members and hires with org keys and start access. %d ACUs per new session, %d prompts/month across the org.", acuLimit, promptLimit)}
	if !v.Connected {
		v.Form = []extensionapi.Field{{Name: "org_id", Label: "Devin organization ID"}, {Name: "api_key", Label: "Service user API key", Secret: true}}
		v.FormNote = "Both are in Devin → Settings → Devin API. Use a service user with limited repository access."
		v.FormRefreshes = true
	} else {
		v.Detail += " Disconnecting does not stop running sessions."
	}
	return v
}

func (e *Ext) SetupForm(ctx context.Context, org, by string, v map[string]string) error {
	id, key := strings.TrimSpace(v["org_id"]), strings.TrimSpace(v["api_key"])
	if !validID.MatchString(id) || key == "" {
		return errors.New("enter a Devin organization ID and API key")
	}
	sealed, err := e.host.Seal(key)
	if err != nil {
		return errors.New("configure the server token key before connecting Devin")
	}
	c := client{e.base, id, key}
	if c.call(ctx, "GET", "?first=1", nil, nil) != nil {
		return errors.New("could not verify Devin access")
	}
	return e.change(ctx, org, func(s *state) error {
		if s.Sealed != "" {
			return errors.New("disconnect Devin before changing credentials")
		}
		s.OrgID, s.Sealed = id, sealed
		return nil
	})
}

func (e *Ext) Disconnect(ctx context.Context, org string) (bool, error) {
	var was bool
	err := e.change(ctx, org, func(s *state) error { was = s.Sealed != ""; *s = state{Month: s.Month, Used: s.Used}; return nil })
	return was, err
}

func (e *Ext) ListCloud(_ context.Context, a extensionapi.CloudScope) ([]extensionapi.CloudAgent, error) {
	s, err := e.load(a.Org)
	if err != nil {
		return nil, err
	}
	var out []extensionapi.CloudAgent
	for _, t := range s.Sessions {
		if t.Actor == a.Actor {
			out = append(out, t.Agent)
		}
	}
	return out, nil
}

// Charge before dispatch, including ambiguous failures. Disconnect and concurrent
// starts must not reset the org-wide count. Never hold the lock over HTTP.
func (e *Ext) open(ctx context.Context, a extensionapi.CloudScope, id string, paid bool) (client, tracked, string, error) {
	s, err := e.load(a.Org)
	if err != nil {
		return client{}, tracked{}, "", err
	}
	if s.Sealed == "" {
		if id != "" {
			return client{}, tracked{}, "", errMissing
		}
		return client{}, tracked{}, "", errors.New("connect Devin Cloud under Connections first")
	}
	t := s.Sessions[id]
	if a.Actor == "" || (id == "" && !paid) || id != "" && t.Actor != a.Actor {
		return client{}, tracked{}, "", errMissing
	}
	key, err := e.host.Unseal(s.Sealed)
	if err != nil {
		return client{}, tracked{}, "", errors.New("could not open Devin credential")
	}
	if paid {
		err = e.change(ctx, a.Org, func(cur *state) error {
			if cur.Sealed != s.Sealed || id != "" && cur.Sessions[id].Remote != t.Remote {
				return errMissing
			}
			month := time.Now().UTC().Format("2006-01")
			if cur.Month != month {
				cur.Month, cur.Used = month, 0
			}
			if cur.Used >= promptLimit {
				return errors.New("Devin monthly prompt limit reached")
			}
			cur.Used++
			return nil
		})
	}
	return client{e.base, s.OrgID, key}, t, s.Sealed, err
}

func (e *Ext) StartCloud(ctx context.Context, a extensionapi.CloudScope, name, prompt string) (extensionapi.CloudAgent, error) {
	var agent extensionapi.CloudAgent
	if strings.TrimSpace(name) == "" || strings.TrimSpace(prompt) == "" {
		return agent, errors.New("cloud agents need a name and prompt")
	}
	c, _, seal, err := e.open(ctx, a, "", true)
	if err != nil {
		return agent, err
	}
	var remote session
	body := map[string]any{"title": name, "prompt": prompt, "max_acu_limit": acuLimit}
	if c.call(ctx, "POST", "", body, &remote) != nil || !validID.MatchString(remote.ID) {
		return agent, errAPI
	}
	var b [12]byte
	rand.Read(b[:])
	agent = extensionapi.CloudAgent{ID: hex.EncodeToString(b[:]), Name: name, Status: "working", Updated: time.Now().UTC()}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	err = e.change(cleanup, a.Org, func(s *state) error {
		if s.Sealed != seal {
			return errors.New("connection changed")
		}
		if s.Sessions == nil {
			s.Sessions = map[string]tracked{}
		}
		s.Sessions[agent.ID] = tracked{a.Actor, remote.ID, agent}
		return nil
	})
	if err != nil {
		if c.call(cleanup, "DELETE", "/"+remote.ID, nil, nil) != nil {
			return agent, fmt.Errorf("tracking failed; check session %s on Devin before retrying", remote.ID)
		}
		return agent, errors.New("could not save the session; terminated it on Devin")
	}
	return agent, nil
}

func (e *Ext) ReadCloud(ctx context.Context, a extensionapi.CloudScope, id string) (extensionapi.CloudAgent, []extensionapi.CloudMessage, error) {
	c, t, _, err := e.open(ctx, a, id, false)
	if err != nil {
		return t.Agent, nil, err
	}
	var s session
	if err = c.call(ctx, "GET", "/"+t.Remote, nil, &s); err != nil {
		return t.Agent, nil, err
	}
	msgs, err := c.messages(ctx, t.Remote)
	if err != nil {
		return t.Agent, nil, err
	}
	out := make([]extensionapi.CloudMessage, 0, len(msgs))
	for _, m := range msgs {
		role := "assistant"
		if m.Source == "user" {
			role = "user"
		} else if m.Source != "devin" {
			continue
		}
		at := time.Unix(m.Created, 0)
		if m.Created > 1e12 {
			at = time.UnixMilli(m.Created)
		}
		out = append(out, extensionapi.CloudMessage{Role: role, Text: m.Text, At: at.UTC()})
	}
	agent := t.Agent
	agent.Status = s.status()
	if agent.Status != t.Agent.Status {
		agent.Updated = time.Now().UTC()
		// List status is only a cache; never hide a live transcript if the cache fails.
		_ = e.change(ctx, a.Org, func(cur *state) error {
			if cur.Sessions[id] == t {
				t.Agent = agent
				cur.Sessions[id] = t
			}
			return nil
		})
	}
	return agent, out, nil
}

func (e *Ext) SendCloud(ctx context.Context, a extensionapi.CloudScope, id, text string) error {
	if strings.TrimSpace(text) == "" || id == "" {
		return errors.New("provide a session and message")
	}
	c, t, _, err := e.open(ctx, a, id, true)
	if err != nil {
		return err
	}
	if err = c.call(ctx, "POST", "/"+t.Remote+"/messages", map[string]string{"message": text}, nil); err != nil {
		return err
	}
	// The provider accepted the message. Retrying a cache miss would pay twice.
	_ = e.change(ctx, a.Org, func(s *state) error {
		if cur, ok := s.Sessions[id]; ok && cur.Remote == t.Remote {
			cur.Agent.Updated = time.Now().UTC()
			cur.Agent.Status = "working"
			s.Sessions[id] = cur
		}
		return nil
	})
	return nil
}

func (e *Ext) StopCloud(ctx context.Context, a extensionapi.CloudScope, id string, force bool) error {
	c, t, _, err := e.open(ctx, a, id, false)
	if err != nil {
		return err
	}
	if !force {
		var s session
		if err = c.call(ctx, "GET", "/"+t.Remote, nil, &s); err != nil {
			return err
		}
		if s.status() == "working" || s.status() == "blocked" {
			return errors.New("Devin is working or blocked; use force to stop it")
		}
	}
	if err = c.call(ctx, "DELETE", "/"+t.Remote, nil, nil); err != nil {
		return err
	}
	return e.change(ctx, a.Org, func(s *state) error { delete(s.Sessions, id); return nil })
}
