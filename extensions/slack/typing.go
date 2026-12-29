package slack

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"time"
)

const defaultTypingTTL = 2 * time.Minute

func (e *Ext) typingTTL() time.Duration {
	if e.TypingTTL > 0 {
		return e.TypingTTL
	}
	return defaultTypingTTL
}

func newTypingID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func pruneExpiredTyping(list []Typing, now time.Time) []Typing {
	return slices.DeleteFunc(list, func(t Typing) bool {
		return !t.ExpiresAt.After(now)
	})
}

func hasStartedThreadTyping(list []Typing, app, channel, threadTS string, now time.Time) bool {
	return slices.ContainsFunc(list, func(t Typing) bool {
		return t.Started && t.ExpiresAt.After(now) && t.App == app && t.Channel == channel && t.Thread == threadTS
	})
}

func intersectAgents(cur, delivered []string) []string {
	if len(delivered) == 0 {
		return nil
	}
	if len(cur) == 0 {
		return slices.Clone(delivered)
	}
	out := make([]string, 0, len(cur))
	for _, a := range cur {
		if slices.Contains(delivered, a) {
			out = append(out, a)
		}
	}
	return out
}

func removeAgent(agents []string, agent string) ([]string, bool) {
	if agent == "" || len(agents) == 0 {
		return nil, true
	}
	if !slices.Contains(agents, agent) {
		return agents, false
	}
	out := make([]string, 0, len(agents)-1)
	for _, a := range agents {
		if a != agent {
			out = append(out, a)
		}
	}
	return out, true
}

// beginTyping reserves a deadline-backed typing lease in shared org state BEFORE delivering the message.
// If a fast reply or receipt clears the agent before startTyping runs, startTyping sees it removed and skips.
func (e *Ext) beginTyping(org, app, channel, threadTS, messageTS string, topLevel bool, agents []string) string {
	if channel == "" || threadTS == "" || len(agents) == 0 {
		return ""
	}
	id := newTypingID()
	now := time.Now().UTC()
	_ = e.update(org, func(s *state) error {
		s.Typing = pruneExpiredTyping(s.Typing, now)
		s.Typing = append(s.Typing, Typing{
			ID:        id,
			App:       app,
			Channel:   channel,
			Thread:    threadTS,
			MessageTS: messageTS,
			Agents:    slices.Clone(agents),
			TopLevel:  topLevel,
			ExpiresAt: now.Add(e.typingTTL()),
		})
		return nil
	})
	return id
}

// cancelTyping drops a reserved lease when delivery failed or Slack refused assistant.threads.setStatus.
func (e *Ext) cancelTyping(org, id string) {
	if id == "" {
		return
	}
	_ = e.update(org, func(s *state) error {
		n := len(s.Typing)
		s.Typing = slices.DeleteFunc(s.Typing, func(t Typing) bool { return t.ID == id })
		if len(s.Typing) == n {
			return errNoChange
		}
		return nil
	})
}

// startTyping sets Slack's native thread status indicator where supported using the existing chat:write scope.
// It degrades silently on workspaces/threads where Slack does not support assistant.threads.setStatus, and
// never posts placeholder messages.
func (e *Ext) startTyping(ctx context.Context, org, app string, cl Client, channel, threadTS, id, status string, delivered []string) {
	if channel == "" || threadTS == "" || status == "" || id == "" || len(delivered) == 0 {
		e.cancelTyping(org, id)
		return
	}
	now := time.Now().UTC()
	var remaining bool
	uerr := e.update(org, func(s *state) error {
		remaining = false
		for i := range s.Typing {
			if s.Typing[i].ID != id {
				continue
			}
			next := intersectAgents(s.Typing[i].Agents, delivered)
			if len(next) == 0 {
				s.Typing = slices.Delete(s.Typing, i, i+1)
				return nil
			}
			s.Typing[i].Agents = next
			s.Typing[i].ExpiresAt = now.Add(e.typingTTL())
			remaining = true
			return nil
		}
		return errNoChange
	})
	if uerr != nil && !errors.Is(uerr, errNoChange) {
		return
	}
	if !remaining {
		return
	}
	_, err := cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
		"channel_id": channel,
		"thread_ts":  threadTS,
		"status":     status,
	})
	if err != nil {
		e.cancelTyping(org, id)
		return
	}
	ttl := e.typingTTL()
	after := time.Now().UTC()
	var stillPresent, stillLive bool
	uerr = e.update(org, func(s *state) error {
		stillPresent, stillLive = false, false
		for i := range s.Typing {
			if s.Typing[i].ID == id {
				s.Typing[i].Started = true
				s.Typing[i].ExpiresAt = after.Add(ttl)
				stillPresent = true
				return nil
			}
		}
		stillLive = hasStartedThreadTyping(s.Typing, app, channel, threadTS, after)
		return errNoChange
	})
	if uerr != nil && !errors.Is(uerr, errNoChange) {
		// Persistence failed, but the lease still expires at its deadline; schedule a sweep so it cannot stick.
		time.AfterFunc(ttl+5*time.Millisecond, func() { e.sweepTyping(org, app, channel, threadTS, cl) })
		return
	}
	if !stillPresent {
		if !stillLive {
			// Cleared while assistant.threads.setStatus was in flight and no newer turn covers the thread.
			_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
				"channel_id": channel,
				"thread_ts":  threadTS,
				"status":     "",
			})
		}
		return
	}
	time.AfterFunc(ttl+5*time.Millisecond, func() { e.sweepTyping(org, app, channel, threadTS, cl) })
}

// sweepTyping prunes expired leases and clears Slack status only when at least one lease for
// (app, channel, threadTS) just expired and no live lease remains for that thread.
func (e *Ext) sweepTyping(org, app, channel, threadTS string, cl Client) {
	now := time.Now().UTC()
	var expiredAny, stillLive bool
	uerr := e.update(org, func(s *state) error {
		expiredAny, stillLive = false, false
		kept := make([]Typing, 0, len(s.Typing))
		for _, t := range s.Typing {
			if !t.ExpiresAt.After(now) {
				if t.App == app && t.Channel == channel && t.Thread == threadTS {
					expiredAny = true
				}
				continue
			}
			if t.Started && t.App == app && t.Channel == channel && t.Thread == threadTS {
				stillLive = true
			}
			kept = append(kept, t)
		}
		if len(kept) == len(s.Typing) {
			return errNoChange
		}
		s.Typing = kept
		return nil
	})
	if uerr != nil && !errors.Is(uerr, errNoChange) {
		return
	}
	if expiredAny && !stillLive {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
			"channel_id": channel,
			"thread_ts":  threadTS,
			"status":     "",
		})
	}
}

// clearTypingSend updates typing leases when an agent posts a reply in a thread or top-level DM.
// Top-level posts in non-DM channels never clear unrelated threads. When started turns already exist
// for this agent in scope, only those started turns are cleared so a newer pending follow-up keeps its
// lease; otherwise only the oldest matching pending lease for this agent is cleared (fast-reply race).
func (e *Ext) clearTypingSend(ctx context.Context, org, app string, cl Client, channel, threadTS string, dm bool, agent string) {
	if channel == "" {
		return
	}
	if threadTS == "" && !dm {
		return
	}
	inScope := func(t Typing) bool {
		if t.App != app || t.Channel != channel {
			return false
		}
		if threadTS != "" {
			return t.Thread == threadTS
		}
		return t.TopLevel
	}
	agentMatches := func(t Typing) bool {
		return agent == "" || len(t.Agents) == 0 || slices.Contains(t.Agents, agent)
	}

	now := time.Now().UTC()
	var toClear []string
	var reassertThread bool
	uerr := e.update(org, func(s *state) error {
		toClear, reassertThread = nil, false
		hasStarted := false
		oldestPending := -1
		for i, t := range s.Typing {
			if !t.ExpiresAt.After(now) || !inScope(t) || !agentMatches(t) {
				continue
			}
			if t.Started {
				hasStarted = true
			} else if oldestPending < 0 {
				oldestPending = i
			}
		}
		if !hasStarted && oldestPending < 0 {
			if threadTS != "" {
				reassertThread = slices.ContainsFunc(s.Typing, func(t Typing) bool {
					return t.ExpiresAt.After(now) && t.Started && t.App == app && t.Channel == channel && t.Thread == threadTS
				})
			}
			return errNoChange
		}
		kept := make([]Typing, 0, len(s.Typing))
		var clearedThreads []string
		for i, t := range s.Typing {
			if !t.ExpiresAt.After(now) {
				continue
			}
			shouldClear := false
			if hasStarted {
				shouldClear = t.Started && inScope(t) && agentMatches(t)
			} else {
				shouldClear = i == oldestPending
			}
			if !shouldClear {
				kept = append(kept, t)
				continue
			}
			next, _ := removeAgent(t.Agents, agent)
			if len(next) > 0 {
				t.Agents = next
				kept = append(kept, t)
				continue
			}
			if t.Started && !(threadTS != "" && t.Thread == threadTS) {
				clearedThreads = append(clearedThreads, t.Thread)
			}
		}
		s.Typing = kept
		if threadTS != "" {
			reassertThread = slices.ContainsFunc(s.Typing, func(t Typing) bool {
				return t.ExpiresAt.After(now) && t.Started && t.App == app && t.Channel == channel && t.Thread == threadTS
			})
		}
		seen := map[string]bool{}
		for _, th := range clearedThreads {
			if !seen[th] && !hasStartedThreadTyping(s.Typing, app, channel, th, now) {
				seen[th] = true
				toClear = append(toClear, th)
			}
		}
		return nil
	})
	if uerr != nil && !errors.Is(uerr, errNoChange) {
		return
	}
	if reassertThread {
		if _, err := cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
			"channel_id": channel,
			"thread_ts":  threadTS,
			"status":     "is typing…",
		}); err == nil {
			if st, gerr := e.get(org); gerr == nil && !hasStartedThreadTyping(st.Typing, app, channel, threadTS, time.Now().UTC()) {
				_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
					"channel_id": channel,
					"thread_ts":  threadTS,
					"status":     "",
				})
			}
		}
	}
	for _, th := range toClear {
		_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
			"channel_id": channel,
			"thread_ts":  th,
			"status":     "",
		})
	}
}

// clearTypingReceipt removes an offline or ended agent from every matching lease in the thread
// (or top-level DM when threadTS is empty), clearing Slack only when no live lease remains.
func (e *Ext) clearTypingReceipt(ctx context.Context, org, app string, cl Client, channel, threadTS, messageTS, agent string) {
	if channel == "" || (threadTS == "" && messageTS == "") {
		return
	}
	matches := func(t Typing) bool {
		if t.App != app || t.Channel != channel {
			return false
		}
		if messageTS != "" && (t.MessageTS == messageTS || t.Thread == messageTS) {
			return true
		}
		if threadTS != "" {
			return t.Thread == threadTS
		}
		return t.TopLevel
	}

	now := time.Now().UTC()
	var toClear []string
	uerr := e.update(org, func(s *state) error {
		toClear = nil
		changed := false
		kept := make([]Typing, 0, len(s.Typing))
		var clearedThreads []string
		for _, t := range s.Typing {
			if !t.ExpiresAt.After(now) {
				changed = true
				continue
			}
			if !matches(t) {
				kept = append(kept, t)
				continue
			}
			next, matched := removeAgent(t.Agents, agent)
			if !matched {
				kept = append(kept, t)
				continue
			}
			changed = true
			if len(next) > 0 {
				t.Agents = next
				kept = append(kept, t)
				continue
			}
			if t.Started {
				clearedThreads = append(clearedThreads, t.Thread)
			}
		}
		if !changed {
			return errNoChange
		}
		s.Typing = kept
		seen := map[string]bool{}
		for _, th := range clearedThreads {
			if !seen[th] && !hasStartedThreadTyping(s.Typing, app, channel, th, now) {
				seen[th] = true
				toClear = append(toClear, th)
			}
		}
		return nil
	})
	if uerr != nil && !errors.Is(uerr, errNoChange) {
		return
	}
	for _, th := range toClear {
		_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
			"channel_id": channel,
			"thread_ts":  th,
			"status":     "",
		})
	}
}
