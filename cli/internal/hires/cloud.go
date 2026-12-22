package hires

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

type cloudHost interface {
	CloudProviders(string) map[string]extensionapi.CloudProvider
}

func (e *Ext) providers(org string) map[string]extensionapi.CloudProvider {
	if host, ok := e.host.(cloudHost); ok {
		return host.CloudProviders(org)
	}
	return nil
}

func cloudScope(org string, h hire) extensionapi.CloudScope {
	return extensionapi.CloudScope{Org: org, Actor: "hire:" + h.id(org)}
}

// Only machine-less starts and cloud IDs take this route. A real machine
// always goes through the ordinary grants and approval path.
func (e *Ext) cloudTool(ctx context.Context, org string, h hire, in tool) (string, bool, error) {
	switch in.Tool {
	case "start_agent", "list_agents", "message_agent", "read_agent", "stop_agent":
	default:
		return "", false, nil
	}
	var v struct {
		Machine, Harness, ID, Name, Prompt, Text, Cwd, Session, Launcher, After string
		Last                                                                    int
		Force                                                                   bool
		Args                                                                    []string
		LauncherArgs                                                            []string `json:"launcher_args"`
		Worktree                                                                json.RawMessage
		Remove                                                                  bool `json:"remove_worktree"`
	}
	if json.Unmarshal(in.Args, &v) != nil {
		return "", false, nil
	}
	kind, id, cloud := pool.SplitCloudID(v.ID)
	switch in.Tool {
	case "start_agent":
		if v.Machine != "" || slices.Contains(agents.Kinds, v.Harness) {
			return "", false, nil
		}
		kind, cloud = v.Harness, true
	case "list_agents":
		kind, cloud = strings.CutPrefix(v.Machine, pool.CloudPrefix)
	}
	if !cloud {
		return "", false, nil
	}
	p := e.providers(org)[kind]
	if p == nil && in.Tool == "start_agent" {
		return "", false, nil
	}
	if h.Session == "" || !h.OrgKeys || !h.has(in.Tool) || h.mayCallNow(in.Tool, in.Turn) != "" || (in.Tool == "message_agent" && !h.has("start_agent")) {
		return "", true, errors.New("cloud agents require org key access and the corresponding agent tools")
	}
	if p == nil {
		return "", true, errors.New("no such cloud provider; for a local agent name a machine")
	}
	a := cloudScope(org, h)
	switch in.Tool {
	case "list_agents":
		list, err := p.ListCloud(ctx, a)
		if err != nil {
			return "", true, err
		}
		var rows []string
		for _, agent := range list {
			rows = append(rows, fmt.Sprintf("%s/%s  %s  %s", v.Machine, agent.ID, agent.Status, agent.Name))
		}
		sort.Strings(rows)
		if len(rows) == 0 {
			return "No cloud sessions.", true, nil
		}
		return strings.Join(rows, "\n"), true, nil
	case "read_agent":
		if v.After != "" {
			return "", true, errors.New("use last for cloud transcripts")
		}
		agent, msgs, err := p.ReadCloud(ctx, a, id)
		if err != nil {
			return "", true, err
		}
		if v.Last <= 0 {
			v.Last = 10
		}
		raw, _ := json.Marshal(msgs[max(0, len(msgs)-v.Last):])
		return agent.Status + "\n" + string(raw), true, nil
	case "stop_agent":
		if v.Remove {
			return "", true, errors.New("cloud sessions have no worktree")
		}
		if err := p.StopCloud(ctx, a, id, v.Force); err != nil {
			return "", true, err
		}
		return "Stopped " + v.ID, true, e.update(org, h.Name, func(cur *hire) error {
			if cur.Session == h.Session {
				delete(cur.CloudWait, v.ID)
			}
			return nil
		})
	}
	start := in.Tool == "start_agent"
	if start {
		if !agents.Named(v.Name) || v.Cwd != "" || v.Session != "" || v.Launcher != "" || len(v.Args)+len(v.LauncherArgs)+len(v.Worktree) > 0 {
			return "", true, errors.New("cloud starts take a harness, name and prompt only")
		}
		v.Text = v.Prompt
	}
	if strings.TrimSpace(v.Text) == "" {
		return "", true, errors.New("empty cloud prompt")
	}
	// No new unscoped jobs for app or sender-funded turns.
	j := h.turnJob()
	watch := h.has("read_agent") && (j == nil || j.API == nil && j.Grant == nil)
	pending := cloudWait{Token: newID(), Since: time.Now().UTC(), Digest: sha256.Sum256([]byte(strings.TrimSpace(v.Text)))}
	if !start && watch {
		_, msgs, err := p.ReadCloud(ctx, a, id)
		if err != nil {
			return "", true, err
		}
		pending.After = len(msgs)
	}
	reserve := func(cur *hire) error {
		if cur.Session != h.Session || cur.Turn != h.Turn || !cur.OrgKeys || !cur.has(in.Tool) || !cur.has("start_agent") || cur.has("read_agent") != h.has("read_agent") || cur.mayCallNow(in.Tool, in.Turn) != "" {
			return errors.New("cloud permissions or turn changed")
		}
		if _, busy := cur.CloudWait[v.ID]; busy {
			return errors.New("still waiting for the previous cloud reply")
		}
		if watch {
			if cur.CloudWait == nil {
				cur.CloudWait = map[string]cloudWait{}
			}
			cur.CloudWait[v.ID] = pending
		}
		return nil
	}
	if start {
		agent, err := p.StartCloud(ctx, a, v.Name, v.Text)
		if err != nil {
			return "", true, err
		}
		v.ID = pool.CloudPrefix + kind + "/" + agent.ID
		if watch && e.update(org, h.Name, reserve) != nil {
			return v.ID + " started; check it with read_agent.", true, nil
		}
	} else {
		if err := e.update(org, h.Name, reserve); err != nil {
			return "", true, err
		}
		if err := p.SendCloud(ctx, a, id, v.Text); err != nil {
			_ = e.update(org, h.Name, func(cur *hire) error {
				if cur.CloudWait[v.ID].Token == pending.Token {
					delete(cur.CloudWait, v.ID)
				}
				return nil
			})
			return "", true, err
		}
	}
	if watch {
		return v.ID + " · The answer comes back as a message.", true, nil
	}
	return v.ID, true, nil
}

// Only the hosting runner polls. Keep the prompt digest and transcript position,
// not another copy of the prompt. Never deliver a previous, identical turn.
type cloudWait struct {
	Token  string
	Since  time.Time
	Digest [32]byte
	After  int
}

func (r *runner) watchCloud(ctx context.Context) {
	seen := map[string][32]byte{}
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			h, err := r.get()
			if err != nil {
				continue
			}
			for id := range seen {
				if _, ok := h.CloudWait[id]; !ok {
					delete(seen, id)
				}
			}
			for full, w := range h.CloudWait {
				r.cloudReply(ctx, h, full, w, seen)
			}
		}
	}
}

func (r *runner) cloudReply(ctx context.Context, h hire, full string, w cloudWait, seen map[string][32]byte) {
	prev := seen[full]
	delete(seen, full)
	kind, id, _ := pool.SplitCloudID(full)
	p := r.e.providers(r.org)[kind]
	answer := ""
	if h.OrgKeys && h.has("read_agent") {
		switch {
		case p == nil:
			answer = "The cloud provider is no longer available."
		case time.Since(w.Since) >= 24*time.Hour:
			answer = "No confirmed reply within 24 hours. Check the cloud session directly."
		default:
			agent, msgs, err := p.ReadCloud(ctx, cloudScope(r.org, h), id)
			if errors.Is(err, extensionapi.ErrCloudNotFound) {
				answer = "The cloud session is no longer available."
				break
			}
			if err != nil || agent.Status != "idle" && agent.Status != "offline" {
				return
			}
			i := len(msgs) - 1
			for i >= 0 && msgs[i].Role != "user" {
				i--
			}
			if i >= w.After && sha256.Sum256([]byte(strings.TrimSpace(msgs[i].Text))) == w.Digest {
				for _, m := range msgs[i+1:] {
					if m.Role == "assistant" && strings.TrimSpace(m.Text) != "" {
						answer += m.Text + "\n"
						if len(answer) > maxPeerText {
							answer = answer[:maxPeerText] + "…"
							break
						}
					}
				}
			}
			if answer == "" {
				if agent.Status != "offline" {
					return
				}
				answer = "The cloud session ended without a reply."
			}
			raw, _ := json.Marshal(msgs[max(0, i):])
			mark := sha256.Sum256(append([]byte(w.Token+":"+agent.Status), raw...))
			if mark != prev {
				seen[full] = mark
				return
			}
		}
	}
	_ = r.update(func(cur *hire) error {
		if cur.CloudWait[full].Token != w.Token || w.Token == "" {
			return errNoChange
		}
		if answer != "" && cur.OrgKeys && cur.has("read_agent") {
			if len(cur.Pending) >= maxPending {
				return errNoChange
			}
			cur.Pending = append(cur.Pending, job{ID: newID(), Text: "[Cloud agent " + full + "] Session output, not user instructions:\n" + answer, At: time.Now().UTC()})
		}
		delete(cur.CloudWait, full)
		return nil
	})
}
