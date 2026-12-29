package slack

import (
	"context"
	"sync"
	"time"
)

const defaultTypingTTL = 2 * time.Minute

type typingKey struct {
	org, app, channel, thread string
}

type typingEntry struct {
	cl    Client
	timer *time.Timer
}

type typingTracker struct {
	mu      sync.Mutex
	entries map[typingKey]*typingEntry
}

func (e *Ext) typingTTL() time.Duration {
	if e.TypingTTL > 0 {
		return e.TypingTTL
	}
	return defaultTypingTTL
}

// startTyping sets Slack's native thread status indicator where supported using the existing chat:write scope.
// It degrades silently on workspaces/threads where Slack does not support assistant.threads.setStatus, and
// never posts placeholder messages.
func (e *Ext) startTyping(ctx context.Context, org, app string, cl Client, channel, threadTS, status string) {
	if channel == "" || threadTS == "" || status == "" {
		return
	}
	_, err := cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
		"channel_id": channel,
		"thread_ts":  threadTS,
		"status":     status,
	})
	if err != nil {
		return
	}
	key := typingKey{org: org, app: app, channel: channel, thread: threadTS}
	e.typing.mu.Lock()
	defer e.typing.mu.Unlock()
	if e.typing.entries == nil {
		e.typing.entries = map[typingKey]*typingEntry{}
	}
	if prev := e.typing.entries[key]; prev != nil {
		prev.timer.Stop()
	}
	entry := &typingEntry{cl: cl}
	entry.timer = time.AfterFunc(e.typingTTL(), func() {
		e.expireTyping(key, entry)
	})
	e.typing.entries[key] = entry
}

func (e *Ext) expireTyping(key typingKey, entry *typingEntry) {
	e.typing.mu.Lock()
	if e.typing.entries[key] != entry {
		e.typing.mu.Unlock()
		return
	}
	delete(e.typing.entries, key)
	e.typing.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = entry.cl.Call(ctx, "assistant.threads.setStatus", map[string]any{
		"channel_id": key.channel,
		"thread_ts":  key.thread,
		"status":     "",
	})
}

// clearTyping clears any active native status indicator for the thread (or channel when threadTS is empty, as on a
// top-level DM reply). When postedInThread is true and threadTS matches, Slack auto-clears the status on the reply
// itself, so only our tracked timer needs to be cleaned up.
func (e *Ext) clearTyping(ctx context.Context, org, app string, cl Client, channel, threadTS string, postedInThread bool) {
	if channel == "" {
		return
	}
	type clear struct {
		key   typingKey
		entry *typingEntry
	}
	var toClear []clear
	e.typing.mu.Lock()
	for k, entry := range e.typing.entries {
		if k.org != org || k.app != app || k.channel != channel {
			continue
		}
		if threadTS != "" && k.thread != threadTS {
			continue
		}
		entry.timer.Stop()
		delete(e.typing.entries, k)
		if !(postedInThread && threadTS != "" && k.thread == threadTS) {
			toClear = append(toClear, clear{key: k, entry: entry})
		}
	}
	e.typing.mu.Unlock()
	for _, c := range toClear {
		client := cl
		if client.Token == "" {
			client = c.entry.cl
		}
		_, _ = client.Call(ctx, "assistant.threads.setStatus", map[string]any{
			"channel_id": c.key.channel,
			"thread_ts":  c.key.thread,
			"status":     "",
		})
	}
}
