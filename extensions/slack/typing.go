package slack

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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

// beginTyping reserves a typing entry in shared org state BEFORE delivering the message to agents.
// If a fast reply (on this server or another replica) calls clearTyping before or during startTyping,
// this entry is removed and startTyping will skip or immediately undo its Slack status update.
func (e *Ext) beginTyping(org, app, channel, threadTS, messageTS string, topLevel bool) string {
	if channel == "" || threadTS == "" {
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
			TopLevel:  topLevel,
			At:        now,
		})
		return nil
	})
	return id
}

// cancelTyping removes a reserved typing entry when delivery did not occur or Slack refused setStatus.
// If the entry had inherited ownership of an active Slack status (promoted from an earlier turn) and
// no other active entry remains for that thread, it clears the status in Slack as well.
func (e *Ext) cancelTyping(ctx context.Context, org, id string, cl Client) {
	if id == "" {
		return
	}
	e.stopTypingTimer(id)
	var removed Typing
	var hadActive, covered bool
	var promotedID string
	_ = e.update(org, func(s *state) error {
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
	e.typing.mu.Lock()
	if e.typing.timers == nil {
		e.typing.timers = map[string]*typingTimer{}
	}
	if prev := e.typing.timers[id]; prev != nil {
		prev.timer.Stop()
	}
	entry := &typingTimer{id: id, cl: cl}
	entry.timer = time.AfterFunc(e.typingTTL(), func() {
		e.expireTyping(org, id, app, channel, threadTS, cl)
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
func (e *Ext) startTyping(ctx context.Context, org, app string, cl Client, channel, threadTS, id, status string) {
	if channel == "" || threadTS == "" || status == "" || id == "" {
		return
	}
	// If a fast reply or ReceiptEnded already cleared this turn while delivery was in flight, skip.
	if st, err := e.get(org); err != nil || !slices.ContainsFunc(st.Typing, func(t Typing) bool { return t.ID == id }) {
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
	_ = e.update(org, func(s *state) error {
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

func (e *Ext) expireTyping(org, id, app, channel, threadTS string, cl Client) {
	e.stopTypingTimer(id)
	var wasActive, covered bool
	var promotedID string
	_ = e.update(org, func(s *state) error {
		wasActive, covered, promotedID = false, false, ""
		found := -1
		for i, t := range s.Typing {
			if t.ID == id {
				found = i
				wasActive = t.Active
				break
			}
		}
		if found < 0 {
			return errNoChange
		}
		s.Typing = slices.Delete(s.Typing, found, found+1)
		if wasActive {
			promotedID, covered = handOffActive(s.Typing, app, channel, threadTS)
		}
		return nil
	})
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

// clearTyping clears any matching native status indicator for the thread (or top-level DM entries only when
// threadTS is empty and dm is true). Top-level posts in non-DM channels never clear unrelated threads.
// Shared org state is updated so clears work across server replicas, and when postedInThread is true with a
// matching threadTS, Slack auto-clears the status on the reply itself without an extra API call.
func (e *Ext) clearTyping(ctx context.Context, org, app string, cl Client, channel, threadTS string, dm, postedInThread bool) {
	if channel == "" {
		return
	}
	if threadTS == "" && !dm {
		return
	}
	matches := func(t Typing) bool {
		if t.App != app || t.Channel != channel {
			return false
		}
		if threadTS != "" {
			return t.Thread == threadTS || (t.MessageTS != "" && t.MessageTS == threadTS)
		}
		return t.TopLevel
	}
	var removed []Typing
	_ = e.update(org, func(s *state) error {
		removed = nil
		kept := make([]Typing, 0, len(s.Typing))
		for _, t := range s.Typing {
			if matches(t) {
				removed = append(removed, t)
			} else {
				kept = append(kept, t)
			}
		}
		if len(removed) == 0 {
			return errNoChange
		}
		s.Typing = kept
		return nil
	})
	seen := map[string]bool{}
	for _, t := range removed {
		e.stopTypingTimer(t.ID)
		if !t.Active {
			continue
		}
		if postedInThread && threadTS != "" && t.Thread == threadTS {
			continue
		}
		if seen[t.Thread] {
			continue
		}
		seen[t.Thread] = true
		_, _ = cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
			"channel_id": channel,
			"thread_ts":  t.Thread,
			"status":     "",
		})
	}
}
