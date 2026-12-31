package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/mods"
)

// The original machine routes and named calls enter the same dispatcher.
// Only the authenticated machine envelope may supply a session.
func (s *Server) baseRPC(name string) func(http.ResponseWriter, *http.Request, caller) {
	return func(w http.ResponseWriter, r *http.Request, c caller) {
		var raw json.RawMessage
		if decode(w, r, &raw) {
			s.runBase(w, r, c, mods.BasePrefix+name, raw, "", false)
		}
	}
}

func (s *Server) runBase(w http.ResponseWriter, r *http.Request, c caller, name string, raw json.RawMessage, agent string, named bool) {
	depth := 0
	if c.mod != nil {
		depth = c.mod.Depth
		if named {
			depth++
		}
	}
	sessionID := func(legacy string) string {
		if c.mod != nil {
			return ""
		}
		if named {
			return agent
		}
		return legacy
	}
	require := func(cap string) error {
		if !c.may(cap) {
			return agentapi.Errorf("forbidden", "mod %s needs %q in its can list", c.mod.Mod, cap)
		}
		return nil
	}
	b := mods.Base{
		List: func(ctx context.Context, sel agentapi.Selector) (any, error) {
			if err := require("list"); err != nil {
				return nil, err
			}
			out := []agentapi.Listed{}
			owner := s.ownerOf(c.org)
			for _, a := range s.agents(c.org) {
				if sel.Matches(a) {
					out = append(out, agentapi.Listed{Agent: a, Owner: owner(a)})
				}
			}
			return out, nil
		},
		Read: func(ctx context.Context, in mods.ReadInput) (any, error) {
			if err := require("read"); err != nil {
				return nil, err
			}
			_, machine, session, err := s.resolveAgent(c.org, in.ID)
			if err != nil {
				return nil, err
			}
			// A mod reads as nobody in particular.
			origin := &agentapi.Origin{}
			if c.mod == nil {
				origin = &agentapi.Origin{Machine: c.machine, Sender: c.machineSource(), Owner: s.store.Owner(c.org, c.machine)}
			}
			out, perr := s.call(r.Context(), c.org, machine, "read", agentapi.LocalRead{ID: session, ReadOptions: in.ReadOptions, Origin: origin})
			if perr != nil {
				return nil, perr
			}
			return json.RawMessage(out), nil
		},
		Ask: func(ctx context.Context, in agentapi.AskRequest) (agentapi.AskResult, error) {
			if err := require("read"); err != nil {
				return agentapi.AskResult{}, err
			}
			id, machine, session, err := s.resolveAgent(c.org, in.ID)
			if err != nil {
				return agentapi.AskResult{}, err
			}
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(agentapi.AskWait + time.Minute))
			a := s.author(r, c, in.From, sessionID(in.Agent))
			answer, perr := s.ask(r.Context(), c.org, machine, Message{From: a.Member, To: s.members(c.org)(id), Text: in.Question},
				agentapi.LocalAsk{ID: session, Question: in.Question, From: a.from, ReplyTo: a.replyTo, Origin: a.origin(machine)})
			s.recordMessage(r, c.org, a.logged(), id, "ask", perr)
			if perr != nil {
				return agentapi.AskResult{}, perr
			}
			return agentapi.AskResult{ID: id, Answer: answer}, nil
		},
		Deliver: func(ctx context.Context, in mods.Delivery) (agentapi.SendResponse, error) {
			var empty agentapi.SendResponse
			a := s.author(r, c, in.From, sessionID(in.Agent))
			once := ""
			if in.IdempotencyKey != "" {
				if c.mod != nil || !in.Target.IsZero() {
					return empty, agentapi.Errorf("bad_request", "an idempotency key is for a message from a machine to whoever one name stands for")
				}
				once = "machine\x00" + c.machine + "\x00" + in.IdempotencyKey
			}
			if !in.Target.IsZero() {
				if err := require("send"); err != nil {
					return empty, err
				}
				if e := checkText(in.Text); e != nil {
					return empty, e
				}
				ids, e := s.targets(c.org, in.Target, a.replyTo)
				if e != nil {
					return empty, e
				}
				return agentapi.SendResponse{Results: s.sendEach(ctx, a, ids, Message{Text: in.Text})}, nil
			}
			m := Message{Text: in.Text}
			if in.Report != "" {
				if c.mod != nil || a.replyTo == "" {
					return empty, agentapi.Errorf("bad_request", "invalid report address")
				}
				a.reportRoute = in.Report
				if once != "" {
					once += "\x00" + in.Report
				}
			}
			if in.ReplyID != "" {
				if c.mod != nil || a.replyTo == "" {
					return empty, agentapi.Errorf("not_found", "no web message to answer here")
				}
				if _, e := s.webReplyUser(c.org, a.replyTo, in.ReplyID); e != nil {
					return empty, e
				}
				var e *agentapi.Error
				m, e = webMessage(in.Text, nil)
				if e != nil {
					return empty, e
				}
				m.ReplyTo = in.ReplyID
			}
			sent, e := s.sendTo(ctx, a, in.To, m, once)
			if e != nil {
				return empty, e
			}
			return sent, nil
		},
	}
	out, err := b.Call(r.Context(), name, raw, depth)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	if named {
		out = map[string]any{"output": out}
	}
	writeJSON(w, http.StatusOK, out)
}
