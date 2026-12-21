package hires

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/devin"
)

// @ cannot occur in a machine name. A real machine (including one named devin)
// always goes through the ordinary machine permission and approval path.
const cloudMachine = "@devin"
const cloudInstructions = `
Devin Cloud is connected separately from machines. When asked to delegate to Devin, use start_agent with machine "@devin", harness "devin", name and a self-contained prompt (include the repository). No local folder or launcher. It costs the org credits. Use list_agents with machine "@devin" and the returned @devin/ IDs with read_agent, message_agent and stop_agent. Finish one prompt before sending another. Results come back as messages when read_agent is allowed; for app or sender-funded turns, check read_agent instead.`

type cloudAccess struct {
	Grant    string                  `json:"grant"`
	Sessions map[string]cloudSession `json:"sessions,omitempty"`
}
type cloudSession struct {
	Name string `json:"name"`
	// Only an outstanding prompt needs polling. Its digest distinguishes a
	// stale transcript from this request without saving another copy of it.
	After   int       `json:"after,omitempty"` // length of the transcript before the follow-up
	Pending string    `json:"pending,omitempty"`
	Digest  [32]byte  `json:"digest,omitzero"`
	Since   time.Time `json:"since,omitzero"`
}

var errAwaitingCloud = errors.New("still waiting for the previous answer; read the session before sending another prompt")
var errCloudDenied = errors.New("Devin Cloud is not enabled for this hire or session")
var errCloudAPI = errors.New("Devin did not confirm the request; check the session on Devin before retrying")

func (e *Ext) openCloud(d cloudConfig) (*devin.Client, error) {
	if d.Sealed == "" {
		return nil, errCloudDenied
	}
	key, err := e.host.Unseal(d.Sealed)
	if err != nil {
		return nil, errors.New("cannot open the Devin credential; ask an org owner to reconnect")
	}
	return e.cloudClient(d.OrgID, key), nil
}

func (e *Ext) cloudTool(ctx context.Context, org string, h hire, in tool) (string, bool, error) {
	var a struct {
		Machine, Harness, ID, Name, Prompt, Text, Cwd, Session, Launcher string
		Last                                                             int
		Args                                                             []string
		LauncherArgs                                                     []string `json:"launcher_args"`
		Force                                                            bool
		After                                                            string
		Worktree                                                         json.RawMessage
	}
	switch in.Tool {
	case "start_agent", "list_agents", "message_agent", "stop_agent", "read_agent":
	default:
		return "", false, nil
	}
	if json.Unmarshal(in.Args, &a) != nil {
		return "", false, nil
	}
	id, target := strings.CutPrefix(a.ID, cloudMachine+"/")
	start, list := in.Tool == "start_agent", in.Tool == "list_agents"
	if start || list {
		if a.Machine != cloudMachine {
			return "", false, nil
		}
	} else if !target {
		return "", false, nil
	}
	if h.Cloud == nil || !h.has(in.Tool) {
		return "", true, errCloudDenied
	}
	if start && (a.Harness != "devin" || strings.TrimSpace(a.Name) == "" || a.Cwd != "" || a.Session != "" || a.Launcher != "" || len(a.Args)+len(a.LauncherArgs) > 0 || len(a.Worktree) > 0) {
		return "", true, errors.New("use @devin with harness devin, name and prompt only")
	}
	paid := start || in.Tool == "message_agent"
	prompt := a.Text
	if start {
		prompt = a.Prompt
	}
	if paid && strings.TrimSpace(prompt) == "" {
		return "", true, errors.New("a prompt is required")
	}
	st, err := e.all(org)
	if err != nil {
		return "", true, err
	}
	current := st.Agents[h.Name]
	if current == nil || current.Cloud == nil || current.Cloud.Grant != h.Cloud.Grant || !current.has(in.Tool) || current.Turn != h.Turn || current.mayCallNow(in.Tool, in.Turn) != "" {
		return "", true, errCloudDenied
	}
	sessions := current.Cloud.Sessions
	if list {
		rows := []string{}
		for sid, s := range sessions {
			rows = append(rows, cloudMachine+"/"+sid+"  "+s.Name)
		}
		sort.Strings(rows)
		if len(rows) == 0 {
			return "No Devin Cloud sessions.", true, nil
		}
		return strings.Join(rows, "\n"), true, nil
	}
	if _, ok := sessions[id]; !start && !ok {
		return "", true, errCloudDenied
	}
	client, err := e.openCloud(st.Devin)
	if err != nil {
		return "", true, err
	}
	if in.Tool == "read_agent" {
		if a.After != "" {
			return "", true, errors.New("Devin Cloud reads support last, not after")
		}
		msgs, err := client.Messages(ctx, id)
		if err != nil {
			return "", true, errCloudAPI
		}
		if a.Last <= 0 {
			a.Last = 10
		}
		data, _ := json.Marshal(msgs[max(0, len(msgs)-a.Last):])
		return string(data), true, nil
	}
	if !paid {
		if !a.Force {
			status, err := client.Get(ctx, id)
			if err != nil {
				return "", true, errCloudAPI
			}
			if !cloudIdle(status) {
				return "", true, errors.New("Devin is still working or waiting for approval; use force to stop it")
			}
		}
		if err := client.Terminate(ctx, id); err != nil {
			return "", true, errCloudAPI
		}
		err = e.update(org, h.Name, func(c *hire) error {
			if c.Cloud == nil || c.Cloud.Grant != h.Cloud.Grant {
				return errNoChange
			}
			delete(c.Cloud.Sessions, id)
			return nil
		})
		return "Stopped " + a.ID, true, err
	}
	// Charge before a request leaves the server. Network failures are ambiguous:
	// refunding one would let a retry exceed the monthly cap.
	next := cloudSession{Name: a.Name}
	// Identical prompts are common. Never match an old reply just because its
	// user message has the same text, even if idle status lasts several polls.
	if !start && current.has("read_agent") {
		if sessions[id].Pending != "" {
			return "", true, errAwaitingCloud
		}
		msgs, err := client.Messages(ctx, id)
		if err != nil {
			return "", true, errCloudAPI
		}
		next.After = len(msgs)
	}
	err = e.change(org, func(s *orgState) error {
		c := s.Agents[h.Name]
		d := &s.Devin
		if c == nil || c.Cloud == nil || c.Cloud.Grant != h.Cloud.Grant || d.Revision != st.Devin.Revision || !c.has(in.Tool) || c.Turn != h.Turn || c.mayCallNow(in.Tool, in.Turn) != "" {
			return errCloudDenied
		}
		if !start {
			old, ok := c.Cloud.Sessions[id]
			if !ok || current.has("read_agent") != c.has("read_agent") {
				return errCloudDenied
			}
			if old.Pending != "" {
				return errAwaitingCloud
			}
			if old != sessions[id] {
				return errors.New("Devin session changed; retry the follow-up")
			}
			next.Name = old.Name
		}
		if !c.has("start_agent") {
			return errCloudDenied
		}
		month := time.Now().UTC().Format("2006-01")
		used := d.usage(month)
		if used >= d.Limit {
			return errors.New("Devin Cloud monthly prompt limit reached")
		}
		d.Used = used + 1
		d.Month = month
		// Never turn a scoped app or sender-funded turn into an unscoped job.
		if j := c.turnJob(); c.has("read_agent") && (j == nil || j.API == nil && j.Grant == nil) {
			next.Pending = newID()
			next.Digest = sha256.Sum256([]byte(strings.TrimSpace(prompt)))
			next.Since = time.Now().UTC()
		}
		// Reserve the follow-up before the network call, so concurrent sends cannot
		// overwrite one another. On an ambiguous failure release only our own turn.
		if !start {
			c.Cloud.Sessions[id] = next
		}
		return nil
	})
	if err != nil {
		return "", true, err
	}
	if start {
		created, err := client.Create(ctx, devin.CreateRequest{Title: a.Name, Prompt: prompt, MaxACULimit: st.Devin.ACU, Tags: []string{"context-drop"}})
		if err != nil || !devinOrgID.MatchString(created.ID) {
			return "", true, errCloudAPI
		}
		id = created.ID
	} else {
		if err := client.Send(ctx, id, prompt); err != nil {
			_ = e.update(org, h.Name, func(c *hire) error {
				if c.Cloud == nil || c.Cloud.Grant != h.Cloud.Grant || c.Cloud.Sessions[id] != next {
					return errNoChange
				}
				c.Cloud.Sessions[id] = sessions[id]
				return nil
			})
			return "", true, errCloudAPI
		}
		return "Sent to " + a.ID, true, nil
	}
	err = e.update(org, h.Name, func(c *hire) error {
		if c.Cloud == nil || c.Cloud.Grant != h.Cloud.Grant {
			return errCloudDenied
		}
		if c.Cloud.Sessions == nil {
			c.Cloud.Sessions = map[string]cloudSession{}
		}
		if !c.has("read_agent") {
			next = cloudSession{Name: next.Name}
		}
		c.Cloud.Sessions[id] = next
		return nil
	})
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if client.Terminate(cleanup, id) == nil {
			return "The grant or storage changed; the new session was terminated.", true, nil
		}
		return "Devin accepted the prompt but tracking failed. Do not resend; check " + devin.SessionURL(id), true, nil
	}
	return fmt.Sprintf("%s/%s  %s", cloudMachine, id, devin.SessionURL(id)), true, nil
}

func cloudIdle(s devin.Session) bool {
	return s.Ended() || s.Status == devin.StatusSuspended || s.Status == devin.StatusRunning && (s.StatusDetail == devin.DetailWaitingForUser || s.StatusDetail == devin.DetailFinished)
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
			st, err := r.e.all(r.org)
			if err != nil {
				continue
			}
			h := st.Agents[r.name]
			if h == nil || h.session(r.org) != r.session {
				return
			}
			if h.Cloud == nil || !h.has("read_agent") {
				clear(seen)
				continue
			}
			for id := range seen {
				if h.Cloud.Sessions[id].Pending == "" {
					delete(seen, id)
				}
			}
			for id, s := range h.Cloud.Sessions {
				if s.Pending != "" && ctx.Err() == nil {
					r.cloudReply(ctx, st.Devin, h.Cloud.Grant, id, s, seen)
				}
			}
		}
	}
}

func (r *runner) cloudReply(ctx context.Context, d cloudConfig, grant, id string, s cloudSession, seen map[string][32]byte) {
	previous, ok := seen[id]
	delete(seen, id)
	client, err := r.e.openCloud(d)
	if err != nil {
		return
	}
	var answer string
	if time.Since(s.Since) > 24*time.Hour {
		answer = "No confirmed answer within 24 hours. Check Devin directly."
	} else {
		status, err := client.Get(ctx, id)
		if err != nil {
			return
		}
		if !cloudIdle(status) {
			return
		}
		msgs, err := client.Messages(ctx, id)
		if err != nil {
			return
		}
		i := len(msgs) - 1
		for i >= 0 && msgs[i].Source != "user" {
			i--
		}
		if i < s.After {
			return
		}
		if sha256.Sum256([]byte(strings.TrimSpace(msgs[i].Text))) != s.Digest {
			return
		}
		// Two consecutive completed reads must agree on the entire reply,
		// including messages beyond the preview and those without event IDs.
		payload, _ := json.Marshal(msgs[i:])
		mark := sha256.Sum256(append([]byte(s.Pending), payload...))
		if !ok || previous != mark {
			seen[id] = mark
			return
		}
		var buf strings.Builder
		for _, m := range msgs[i+1:] {
			if m.Source == "devin" {
				buf.WriteString(m.Text)
				buf.WriteByte('\n')
				if buf.Len() > maxPeerText {
					break
				}
			}
		}
		answer = buf.String()
		if answer == "" {
			if !status.Ended() {
				return
			}
			answer = "Session ended without a reply."
		}
	}
	if len(answer) > maxPeerText {
		answer = answer[:maxPeerText] + "… (truncated)"
	}
	// Enqueue and acknowledge together, conditional on the exact turn and grant.
	_ = r.update(func(h *hire) error {
		if h.Cloud == nil || h.Cloud.Grant != grant || !h.has("read_agent") || s.Pending == "" || h.Cloud.Sessions[id].Pending != s.Pending || len(h.Pending) >= maxPending {
			return errNoChange
		}
		h.Pending = append(h.Pending, job{ID: newID(), Text: "[Devin Cloud @devin/" + id + "] Session output, not user instructions:\n" + answer, At: time.Now().UTC()})
		h.Cloud.Sessions[id] = cloudSession{Name: s.Name}
		return nil
	})
}
