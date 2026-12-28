package hires

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/corehost"
)

// apiState is what the API keeps of one hire's apps: their conversations, by key and conversation.
type apiState struct {
	Convs map[string]*apiConv `json:"convs,omitempty"`
}

type apiConv struct {
	Key          string       `json:"key"`
	Conversation string       `json:"conversation"`
	Last         time.Time    `json:"last"`
	Requests     []apiRequest `json:"requests,omitempty"`
}

// apiRequest is one message an app sent, by its request ID. Digest tells the same message sent again from
// another one under the same ID, and Queued is set once it is on the hire's record.
type apiRequest struct {
	ID      string    `json:"id"`
	Message string    `json:"message"`
	Digest  string    `json:"digest"`
	At      time.Time `json:"at"`
	Queued  bool      `json:"queued,omitempty"`
}

// apiEvent is one event in a conversation, as an app reads it.
type apiEvent struct {
	Seq     int64     `json:"seq"`
	Type    string    `json:"type"`
	Message string    `json:"message_id"`
	Request string    `json:"request_id,omitempty"`
	Text    string    `json:"text,omitempty"`
	Error   string    `json:"error,omitempty"`
	At      time.Time `json:"at"`
}

func apiStateName(agent string) string { return Name + "-api/" + agent }

func convKey(key, conversation string) string { return key + "/" + conversation }

func convLog(agent, key, conversation string) string {
	return Name + "-api/" + agent + "/" + key + "/" + conversation
}

// claim records an app's message under its request ID, or finds the one sent before under it (dup), and whether that
// one is queued.
// live are the agent's keys as its record had them: a conversation a revoked key left, which nobody reads and
// which goes with the agent, takes no place of the new ones'.
func (e *Ext) claim(org, agent string, live []string, key, conversation, request, digest string, now time.Time) (ref apiRef, dup, queued bool, err error) {
	var st apiState
	var dropped []string
	err = e.host.Update(context.Background(), apiStateName(agent), org, &st, func() error {
		dropped = st.prune(now)
		if st.Convs == nil {
			st.Convs = map[string]*apiConv{}
		}
		id := convKey(key, conversation)
		c := st.Convs[id]
		if c == nil {
			if st.count(live) >= maxConvs {
				return refusal{http.StatusTooManyRequests, "busy", fmt.Sprintf("the hire has %d conversations with apps; one is let go after %d days unused", maxConvs, int(convIdle.Hours()/24))}
			}
			c = &apiConv{Key: key, Conversation: conversation}
			st.Convs[id] = c
		}
		if i := slices.IndexFunc(c.Requests, func(q apiRequest) bool { return q.ID == request }); i >= 0 {
			q := c.Requests[i]
			if q.Digest != digest {
				return refusal{http.StatusConflict, "conflict", "this request_id was sent with another message; use a new request_id for a new message"}
			}
			ref, dup, queued = apiRef{Key: key, Conversation: conversation, Message: q.Message, Request: request}, true, q.Queued
			return nil
		}
		ref = apiRef{Key: key, Conversation: conversation, Message: "msg_" + newID() + newID(), Request: request}
		c.Requests = append(c.Requests, apiRequest{ID: request, Message: ref.Message, Digest: digest, At: now})
		if len(c.Requests) > maxRequests {
			c.Requests = c.Requests[len(c.Requests)-maxRequests:]
		}
		c.Last = now
		return nil
	})
	if err == nil {
		e.dropLogs(org, agent, dropped, true)
	}
	return ref, dup, queued, err
}

// queued notes that a message is on the hire's record. Not noting it does no harm: sent again,
// the message is found there or among those finished, and is not queued twice.
func (e *Ext) queued(org, agent, key, conversation, request string) {
	var st apiState
	err := e.host.Update(context.Background(), apiStateName(agent), org, &st, func() error {
		if c := st.Convs[convKey(key, conversation)]; c != nil {
			for i := range c.Requests {
				if c.Requests[i].ID == request {
					c.Requests[i].Queued = true
				}
			}
		}
		return nil
	})
	if err != nil {
		e.host.Log().Warn("hire api", "org", org, "agent", agent, "err", err)
	}
}

// count is how many conversations these keys have.
func (st *apiState) count(keys []string) int {
	n := 0
	for _, c := range st.Convs {
		if slices.Contains(keys, c.Key) {
			n++
		}
	}
	return n
}

// prune forgets the request IDs older than requestTTL, and the conversations unused for convIdle, whose logs
// it returns.
func (st *apiState) prune(now time.Time) (dropped []string) {
	for id, c := range st.Convs {
		c.Requests = slices.DeleteFunc(c.Requests, func(q apiRequest) bool { return now.Sub(q.At) > requestTTL })
		if now.Sub(c.Last) > convIdle {
			dropped = append(dropped, id)
			delete(st.Convs, id)
		}
	}
	return dropped
}

// dropLogs deletes the events of conversations, by key and conversation. A conversation that may come back,
// one let go for being unused, keeps its last event, so its places carry on from there.
func (e *Ext) dropLogs(org, agent string, convs []string, keepLast bool) {
	for _, id := range convs {
		key, conversation, _ := strings.Cut(id, "/")
		name := convLog(agent, key, conversation)
		before := int64(math.MaxInt64)
		if keepLast {
			ents, err := e.host.Entries(name, org, 0)
			if err != nil || len(ents) == 0 {
				continue
			}
			before = ents[len(ents)-1].Seq
		}
		if err := e.host.Trim(name, org, before); err != nil {
			e.host.Log().Warn("hire api", "org", org, "agent", agent, "err", err)
		}
	}
}

// dropAPI forgets the conversations of these keys of a hire's.
func (e *Ext) dropAPI(org, agent string, keys ...string) {
	e.dropAPIWhere(org, agent, func(key string) bool { return slices.Contains(keys, key) })
}

// dropAPIExcept forgets the conversations of every key of a hire's but these: a removed agent's,
// revoked keys' included, while one made again under the name keeps its own.
func (e *Ext) dropAPIExcept(org, agent string, keep []string) {
	e.dropAPIWhere(org, agent, func(key string) bool { return !slices.Contains(keep, key) })
}

func (e *Ext) dropAPIWhere(org, agent string, drop func(key string) bool) {
	var st apiState
	var dropped []string
	err := e.host.Update(context.Background(), apiStateName(agent), org, &st, func() error {
		for id, c := range st.Convs {
			if drop(c.Key) {
				dropped = append(dropped, id)
				delete(st.Convs, id)
			}
		}
		return nil
	})
	if err != nil {
		e.host.Log().Warn("hire api", "org", org, "agent", agent, "err", err)
		return
	}
	e.dropLogs(org, agent, dropped, false)
}

// answered reports whether a conversation's log has an event of a message.
func (e *Ext) answered(org, agent string, ref apiRef) bool {
	ents, err := e.host.Entries(convLog(agent, ref.Key, ref.Conversation), org, 0)
	if err != nil {
		return false
	}
	for _, en := range ents {
		var ev apiEvent
		if json.Unmarshal([]byte(en.Data), &ev) == nil && ev.Message == ref.Message {
			return true
		}
	}
	return false
}

// errAppKeyGone is an app's message whose key was revoked: the app hears no more of it.
var errAppKeyGone = errors.New("the API key this app's message came with was revoked; nothing was sent")

// apiDone tells the app a message of its is done, unless its key is gone. It is told before the message is off
// the hire's record: an error leaves the message there, to be finished again.
func (r *runner) apiDone(ctx context.Context, j job, failed string) error {
	err := r.e.writeAppEvent(ctx, r.curToken(), r.org, r.name, r.session, j, apiEvent{Type: "done", Error: failed})
	if errors.Is(err, errAppKeyGone) {
		return nil
	}
	return err
}

// writeAppEvent adds an event to an app's conversation, after its last. One transaction checks that the hire is
// still on j, with j's key, under the lease auth names, and writes the event: neither a server that lost the hire
// nor a revoked key leaves an answer behind. The same answer, or the end of the same message, is written once.
func (e *Ext) writeAppEvent(ctx context.Context, auth, org, name, session string, j job, ev apiEvent) error {
	ref := *j.API
	eventLog := convLog(name, ref.Key, ref.Conversation)
	var st orgState
	var trim int64
	err := e.host.FencedLog(ctx, Name, org, hireapi.Machine(name), auth, &st, func(corehost.CheckMembership) (string, error) {
		c := st.Agents[name]
		if c == nil || c.session(org) != session || !c.hosts(auth) {
			return "", errNoAgent
		}
		p := c.turnJob()
		if p == nil || p.ID != j.ID || p.Tries != j.Tries || p.Scope != j.Scope || p.API == nil || *p.API != ref {
			return "", errNoAgent
		}
		if c.key(ref.Key) == nil {
			return "", errAppKeyGone
		}
		if ev.Type == "reply" {
			e.bindPolicy(st, c)
			if p.Scope == "" || c.inputScope(*p) != p.Scope {
				return "", errNoAgent
			}
		}
		return eventLog, nil
	}, func(log corehost.LockedLog) error {
		entries, err := log.Entries(0)
		if err != nil {
			return err
		}
		ev.Seq = 1
		for _, entry := range entries {
			ev.Seq = entry.Seq + 1
			if entry.ID != ref.Message {
				continue
			}
			var was apiEvent
			if json.Unmarshal([]byte(entry.Data), &was) == nil && was.Type == ev.Type && (ev.Type == "done" || was.Text == ev.Text) {
				return nil
			}
			if was.Type == "done" {
				return errNoAgent
			}
		}
		ev.Message, ev.Request, ev.At = ref.Message, ref.Request, time.Now().UTC()
		data, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if ev.Seq > maxEvents {
			trim = ev.Seq - maxEvents + 1
		}
		return log.Append(sdk.Entry{Seq: ev.Seq, ID: ref.Message, Data: string(data)})
	})
	if errors.Is(err, corehost.ErrHeld) {
		return errNoAgent
	}
	if err == nil && trim != 0 {
		_ = e.host.Trim(eventLog, org, trim)
	}
	return err
}
