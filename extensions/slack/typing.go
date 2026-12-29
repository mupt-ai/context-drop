package slack

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"sync"
	"time"
)

const defaultTypingTTL = 2 * time.Minute

type typingTimer struct {
	id    string
	cl    Client
	timer *time.Timer
}

type typingTracker struct {
	mu     sync.Mutex
	timers map[string]*typingTimer // typing ID -> active TTL timer
}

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

func (e *Ext) pruneTyping(list []Typing, now time.Time) []Typing {
	cutoff := now.Add(-e.typingTTL() - 30*time.Second)
	return slices.DeleteFunc(list, func(t Typing) bool {
		return !t.At.IsZero() && t.At.Before(cutoff)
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

// beginTyping reserves a typing entry in shared org state BEFORE delivering the message to agents.
// If a fast reply (on this server or another replica) calls clearTypingSend/clearTypingReceipt before
// or during startTyping, the agent is removed and startTyping skips or immediately undoes its status.
func (e *Ext) beginTyping(org, app, channel, threadTS, messageTS string, topLevel bool, agents []string) string {
	if channel == "" || threadTS == "" || len(agents) == 0 {
		return ""
	}
	id := newTypingID()
	now := time.Now().UTC()
	_ = e.update(org, func(s *state) error {
		s.Typing = e.pruneTyping(s.Typing, now)
		s.Typing = append(s.Typing, Typing{
			ID:        id,
			App:       app,
			Channel:   channel,
			Thread:    threadTS,
			MessageTS: messageTS,
			Agents:    slices.Clone(agents),
			TopLevel:  topLevel,
			At:        now,
		})
		return nil
	})
	return id
}

// cancelTyping removes a reserved typing entry when delivery did not occur or Slack refused setStatus.
// If the entry had inherited ownership of an active Slack status (promoted from an earlier turn) and
// no other entry remains for that thread, it clears the status in Slack as well.
func (e *Ext) cancelTyping(ctx context.Context, org, id string, cl Client) {
	if id == "" {
		return
	}
	var removed Typing
	var hadActive, covered bool
	var promotedID string
	uerr := e.update(org, func(s *state) error {
		removed, hadActive, covered, promotedID = Typing{}, false, false, ""
		found := -1
		for i, t := range s.Typing {
			if t.ID == id {
				found = i
				removed = t
				hadActive = t.Active
				break
			}
		}
		if found < 0 {
			return errNoChange
		}
		s.Typing = slices.Delete(s.Typing, found, found+1)
		if hadActive {
			promotedID, covered = handOffActive(s.Typing, removed.App, removed.Channel, removed.Thread)
		}
		return nil
	})
	if uerr != nil && !errors.Is(uerr, errNoChange) {
		return // leave any existing timer intact so expiry still cleans up
	}
	e.stopTypingTimer(id)
	if !hadActive {
		return
	}
	if promotedID != "" {
		e.scheduleTypingTimer(org, promotedID, removed.App, removed.Channel, removed.Thread, cl)
		return
	}
	if !covered && cl.Token != "" {
		_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
			"channel_id": removed.Channel,
			"thread_ts":  removed.Thread,
			"status":     "",
		})
	}
}

func (e *Ext) stopTypingTimer(id string) {
	e.typing.mu.Lock()
	if t := e.typing.timers[id]; t != nil {
		t.timer.Stop()
		delete(e.typing.timers, id)
	}
	e.typing.mu.Unlock()
}

func (e *Ext) scheduleTypingTimer(org, id, app, channel, threadTS string, cl Client) {
	e.scheduleTypingTimerIn(org, id, app, channel, threadTS, cl, e.typingTTL(), false, 0)
}

func (e *Ext) scheduleTypingTimerIn(org, id, app, channel, threadTS string, cl Client, delay time.Duration, assumedActive bool, attempt int) {
	e.typing.mu.Lock()
	if e.typing.timers == nil {
		e.typing.timers = map[string]*typingTimer{}
	}
	if prev := e.typing.timers[id]; prev != nil {
		prev.timer.Stop()
	}
	entry := &typingTimer{id: id, cl: cl}
	entry.timer = time.AfterFunc(delay, func() {
		e.expireTyping(org, id, app, channel, threadTS, cl, assumedActive, attempt)
	})
	e.typing.timers[id] = entry
	e.typing.mu.Unlock()
}

// handOffActive checks whether another entry covers (app, channel, threadTS). If an active entry already
// exists, it returns ("", true). If only a pending entry exists, it promotes that pending entry to Active
// so ownership of the live Slack status (and cleanup on cancel/clear/expiry) is never lost, returning
// (promotedID, true). Otherwise it returns ("", false), meaning the caller should clear Slack.
func handOffActive(list []Typing, app, channel, threadTS string) (promotedID string, covered bool) {
	pendingIdx := -1
	for i := range list {
		t := &list[i]
		if t.App != app || t.Channel != channel || t.Thread != threadTS {
			continue
		}
		if t.Active {
			return "", true
		}
		if pendingIdx < 0 {
			pendingIdx = i
		}
	}
	if pendingIdx >= 0 {
		list[pendingIdx].Active = true
		return list[pendingIdx].ID, true
	}
	return "", false
}

// startTyping sets Slack's native thread status indicator where supported using the existing chat:write scope.
// It degrades silently on workspaces/threads where Slack does not support assistant.threads.setStatus, and
// never posts placeholder messages.
func (e *Ext) startTyping(ctx context.Context, org, app string, cl Client, channel, threadTS, id, status string, delivered []string) {
	if channel == "" || threadTS == "" || status == "" || id == "" || len(delivered) == 0 {
		e.cancelTyping(ctx, org, id, cl)
		return
	}
	// Narrow the reserved entry to agents that actually received the message; if all of them already
	// answered or ended while delivery was in flight, skip setting Slack status.
	var remaining bool
	uerr := e.update(org, func(s *state) error {
		remaining = false
		for i := range s.Typing {
			if s.Typing[i].ID != id {
				continue
			}
			next := intersectAgents(s.Typing[i].Agents, delivered)
			if len(next) == 0 {
				return errNoChange
			}
			s.Typing[i].Agents = next
			remaining = true
			return nil
		}
		return errNoChange
	})
	if uerr != nil && !errors.Is(uerr, errNoChange) {
		return
	}
	if !remaining {
		e.cancelTyping(ctx, org, id, cl)
		return
	}
	_, err := cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
		"channel_id": channel,
		"thread_ts":  threadTS,
		"status":     status,
	})
	if err != nil {
		e.cancelTyping(ctx, org, id, cl)
		return
	}
	var stillPending, covered bool
	var promotedID string
	uerr = e.update(org, func(s *state) error {
		stillPending, covered, promotedID = false, false, ""
		for i := range s.Typing {
			if s.Typing[i].ID == id {
				s.Typing[i].Active = true
				stillPending = true
				return nil
			}
		}
		promotedID, covered = handOffActive(s.Typing, app, channel, threadTS)
		if promotedID != "" {
			return nil
		}
		return errNoChange
	})
	if uerr != nil && !errors.Is(uerr, errNoChange) {
		e.scheduleTypingTimerIn(org, id, app, channel, threadTS, cl, e.typingTTL(), true, 0)
		return
	}
	if !stillPending {
		if promotedID != "" {
			e.scheduleTypingTimer(org, promotedID, app, channel, threadTS, cl)
		} else if !covered {
			// Cleared while assistant.threads.setStatus was in flight and no newer turn exists: undo immediately.
			_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
				"channel_id": channel,
				"thread_ts":  threadTS,
				"status":     "",
			})
		}
		return
	}
	e.scheduleTypingTimer(org, id, app, channel, threadTS, cl)
}

func (e *Ext) expireTyping(org, id, app, channel, threadTS string, cl Client, assumedActive bool, attempt int) {
	var wasActive, covered bool
	var promotedID string
	uerr := e.update(org, func(s *state) error {
		wasActive, covered, promotedID = assumedActive, false, ""
		found := -1
		for i, t := range s.Typing {
			if t.ID == id {
				found = i
				if t.Active {
					wasActive = true
				}
				break
			}
		}
		if found >= 0 {
			s.Typing = slices.Delete(s.Typing, found, found+1)
		}
		if wasActive {
			promotedID, covered = handOffActive(s.Typing, app, channel, threadTS)
		}
		if found < 0 && promotedID == "" {
			return errNoChange
		}
		return nil
	})
	if uerr != nil && !errors.Is(uerr, errNoChange) {
		if attempt < 3 {
			retry := min(5*time.Second, e.typingTTL())
			e.scheduleTypingTimerIn(org, id, app, channel, threadTS, cl, retry, assumedActive, attempt+1)
			return
		}
		e.stopTypingTimer(id)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
			"channel_id": channel,
			"thread_ts":  threadTS,
			"status":     "",
		})
		return
	}
	e.stopTypingTimer(id)
	if !wasActive {
		return
	}
	if promotedID != "" {
		e.scheduleTypingTimer(org, promotedID, app, channel, threadTS, cl)
		return
	}
	if covered {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
		"channel_id": channel,
		"thread_ts":  threadTS,
		"status":     "",
	})
}

// clearTypingSend updates typing state when an agent posts a reply in a thread or top-level DM.
// Top-level posts in non-DM channels never clear unrelated threads. When active turns already exist for
// this agent in the thread/DM, only those active turns are cleared so a newer follow-up message whose
// delivery is still in flight keeps its pending entry. When no active turn exists yet (a fast reply
// racing startTyping), only the oldest matching pending entry for this agent is cleared.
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

	type promoted struct {
		id, thread string
	}
	var toClear []string
	var stoppedIDs []string
	var promotedList []promoted
	var reassertThread bool
	uerr := e.update(org, func(s *state) error {
		toClear, stoppedIDs, promotedList, reassertThread = nil, nil, nil, false
		hasActive := false
		oldestPending := -1
		for i, t := range s.Typing {
			if !inScope(t) || !agentMatches(t) {
				continue
			}
			if t.Active {
				hasActive = true
			} else if oldestPending < 0 {
				oldestPending = i
			}
		}
		if !hasActive && oldestPending < 0 {
			// Still check if another agent is actively working in this thread so we can restore
			// the thread status that Slack auto-cleared on this post.
			if threadTS != "" {
				reassertThread = slices.ContainsFunc(s.Typing, func(t Typing) bool {
					return t.Active && t.App == app && t.Channel == channel && t.Thread == threadTS
				})
			}
			return errNoChange
		}
		kept := make([]Typing, 0, len(s.Typing))
		var clearedActiveThreads []string
		for i, t := range s.Typing {
			shouldClear := false
			if hasActive {
				shouldClear = t.Active && inScope(t) && agentMatches(t)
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
			stoppedIDs = append(stoppedIDs, t.ID)
			if t.Active && !(threadTS != "" && t.Thread == threadTS) {
				clearedActiveThreads = append(clearedActiveThreads, t.Thread)
			}
		}
		s.Typing = kept
		if threadTS != "" {
			reassertThread = slices.ContainsFunc(s.Typing, func(t Typing) bool {
				return t.Active && t.App == app && t.Channel == channel && t.Thread == threadTS
			})
		}
		seen := map[string]bool{}
		for _, th := range clearedActiveThreads {
			if seen[th] {
				continue
			}
			seen[th] = true
			if pid, covered := handOffActive(s.Typing, app, channel, th); pid != "" {
				promotedList = append(promotedList, promoted{id: pid, thread: th})
			} else if !covered {
				toClear = append(toClear, th)
			}
		}
		return nil
	})
	if uerr != nil && !errors.Is(uerr, errNoChange) {
		return
	}
	for _, id := range stoppedIDs {
		e.stopTypingTimer(id)
	}
	for _, p := range promotedList {
		e.scheduleTypingTimer(org, p.id, app, channel, p.thread, cl)
	}
	if reassertThread {
		if _, err := cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
			"channel_id": channel,
			"thread_ts":  threadTS,
			"status":     "is typing…",
		}); err == nil {
			var covered bool
			var promotedID string
			if rerr := e.update(org, func(s *state) error {
				covered, promotedID = false, ""
				promotedID, covered = handOffActive(s.Typing, app, channel, threadTS)
				if promotedID != "" {
					return nil
				}
				return errNoChange
			}); rerr == nil || errors.Is(rerr, errNoChange) {
				if promotedID != "" {
					e.scheduleTypingTimer(org, promotedID, app, channel, threadTS, cl)
				} else if !covered {
					// The remaining turn finished while reassert was in flight: undo immediately.
					_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
						"channel_id": channel,
						"thread_ts":  threadTS,
						"status":     "",
					})
				}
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

// clearTypingReceipt updates typing state when an agent ends or goes offline in a conversation.
// It removes that agent from every matching entry in the thread (or top-level DM when threadTS is empty)
// so sibling in-flight messages do not keep a stale indicator, while leaving other working agents intact.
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

	type promoted struct {
		id, thread string
	}
	var toClear []string
	var stoppedIDs []string
	var promotedList []promoted
	uerr := e.update(org, func(s *state) error {
		toClear, stoppedIDs, promotedList = nil, nil, nil
		changed := false
		kept := make([]Typing, 0, len(s.Typing))
		var clearedActiveThreads []string
		for _, t := range s.Typing {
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
			stoppedIDs = append(stoppedIDs, t.ID)
			if t.Active {
				clearedActiveThreads = append(clearedActiveThreads, t.Thread)
			}
		}
		if !changed {
			return errNoChange
		}
		s.Typing = kept
		seen := map[string]bool{}
		for _, th := range clearedActiveThreads {
			if seen[th] {
				continue
			}
			seen[th] = true
			if pid, covered := handOffActive(s.Typing, app, channel, th); pid != "" {
				promotedList = append(promotedList, promoted{id: pid, thread: th})
			} else if !covered {
				toClear = append(toClear, th)
			}
		}
		return nil
	})
	if uerr != nil && !errors.Is(uerr, errNoChange) {
		return
	}
	for _, id := range stoppedIDs {
		e.stopTypingTimer(id)
	}
	for _, p := range promotedList {
		e.scheduleTypingTimer(org, p.id, app, channel, p.thread, cl)
	}
	for _, th := range toClear {
		_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
			"channel_id": channel,
			"thread_ts":  th,
			"status":     "",
		})
	}
}
