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

	"contextdrop.dev/context-drop/extensions/sdk"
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

// event adds an event to a conversation's log, at the place after its last.
func (e *Ext) event(org, agent string, ref apiRef, ev apiEvent) error {
	name := convLog(agent, ref.Key, ref.Conversation)
	ev.Message, ev.Request, ev.At = ref.Message, ref.Request, time.Now().UTC()
	for range 10 {
		ents, err := e.host.Entries(name, org, 0)
		if err != nil {
			return err
		}
		// The same answer, or the same message done, is written once: a tool call cut off by a restart may
		// be made again, and a message finished again after one.
		for _, en := range ents {
			var was apiEvent
			if json.Unmarshal([]byte(en.Data), &was) == nil && was.Message == ev.Message && was.Type == ev.Type && was.Text == ev.Text {
				return nil
			}
		}
		ev.Seq = 1
		if len(ents) > 0 {
			ev.Seq = ents[len(ents)-1].Seq + 1
		}
		data, _ := json.Marshal(ev)
		err = e.host.Append(name, org, sdk.Entry{Seq: ev.Seq, ID: ev.Message, Data: string(data)})
		if errors.Is(err, sdk.ErrWritten) {
			continue
		}
		if err == nil && ev.Seq > maxEvents {
			err = e.host.Trim(name, org, ev.Seq-maxEvents+1)
		}
		return err
	}
	return errors.New("the conversation is being written too fast; try again")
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

// apiDone tells the app a message of its is done, unless its key is gone. An error is the store's: the
// message stays on the queue, to be finished again.
func (e *Ext) apiDone(org, agent string, j job, failed string) error {
	c, err := e.get(org, agent)
	if errors.Is(err, errNoAgent) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.key(j.API.Key) == nil {
		return nil
	}
	if err := e.event(org, agent, *j.API, apiEvent{Type: "done", Error: failed}); err != nil {
		return err
	}
	// Revoked while it was written: its conversations are deleted already, and this one goes too.
	if now, err := e.get(org, agent); err == nil && now.key(j.API.Key) == nil {
		e.dropLogs(org, agent, []string{convKey(j.API.Key, j.API.Conversation)}, false)
	}
	return nil
}
