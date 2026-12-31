package orgserver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
)

// GET /v1/members/{id}/events is what an agent has said and done: a page of it as JSON, or as a stream that
// goes on with each new event. Nothing is kept here: the machine that runs the agent reads its transcript, and
// a stream asks it again and again, each time waiting there for something new.

const (
	// apiEventsWait is how long one ask of a stream waits at the machine, and also how often a quiet stream
	// is written to, so that nothing in between takes it for dead.
	apiEventsWait = 15 * time.Second
	// apiLook is how often a stream looks at its agent's status and session.
	apiLook = time.Second
	// apiEndedAfter is how long an agent is missing from its machine's list before its stream says it ended.
	apiEndedAfter = 5 * time.Second
	// apiKeyLook is how often a stream checks that its key still works.
	apiKeyLook = 5 * time.Second
)

// apiAgentEvent is an event with the ID a caller goes on from: the session it is in and its place there, since an
// agent that clears its context goes on in another.
type apiAgentEvent struct {
	ID string `json:"id"`
	agentapi.Event
	// Seq hides the event's own: the place is in the ID.
	Seq any `json:"seq,omitempty"`
}

func eventID(session string, seq int64) string { return session + "." + strconv.FormatInt(seq, 10) }

func splitEventID(id string) (session string, seq int64, ok bool) {
	session, n, ok := strings.Cut(id, ".")
	seq, err := strconv.ParseInt(n, 10, 64)
	return session, seq, ok && err == nil && seq >= 0 && agentapi.ValidSessionID(session)
}

func (s *Server) machineEvents(ctx context.Context, org, machine string, in agentapi.LocalEvents) (agentapi.EventsResult, *agentapi.Error) {
	var out agentapi.EventsResult
	raw, perr := s.callFor(ctx, time.Duration(in.WaitMS)*time.Millisecond+30*time.Second, org, machine, agentapi.CallEvents, in)
	if perr != nil {
		return out, perr
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, agentapi.Errorf("bad_reply", "the machine's answer could not be read")
	}
	return out, nil
}

func (s *Server) handleAPIEvents(w http.ResponseWriter, r *http.Request, c apiCaller) {
	q := r.URL.Query()
	stream := strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	a, session, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	in := agentapi.LocalEvents{ID: session, Limit: agentapi.MaxEvents, Full: q.Get("full") == "true", Origin: s.apiOrigin(c, a.Machine)}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > agentapi.MaxEvents {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("limit is 1 to %d", agentapi.MaxEvents))
			return
		}
		in.Limit = n
	}
	after, before := q.Get("after"), q.Get("before")
	if last := r.Header.Get("Last-Event-ID"); stream && last != "" {
		after = last
	}
	if after != "" && before != "" || stream && before != "" {
		writeError(w, http.StatusBadRequest, "bad_request", "pass after or before, not both; a stream takes only after")
		return
	}
	cleared := false
	if place := cmp.Or(after, before); place != "" {
		of, seq, ok := splitEventID(place)
		if !ok {
			writeError(w, http.StatusBadRequest, "bad_request", "after and before take the id of an event")
			return
		}
		cleared = of != session
		switch {
		case cleared && !stream:
			writeError(w, http.StatusGone, "cleared", "the agent cleared its context since that event; ask without after or before for what it has done since")
			return
		case cleared:
			in.FromStart = true
		case after != "":
			// The first place there is, before any event, is still a place.
			in.After, in.FromStart = seq, seq == 0
		default:
			in.Before = seq
		}
	}
	if stream {
		s.streamEvents(w, r, c, a, in, cleared, after == "")
		return
	}
	out, perr := s.machineEvents(r.Context(), c.org, a.Machine, in)
	if perr != nil {
		apiFail(w, perr)
		return
	}
	events := make([]apiAgentEvent, len(out.Events))
	for i, e := range out.Events {
		events[i] = apiAgentEvent{ID: eventID(session, e.Seq), Event: e}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "more": out.More})
}

// apiNow is how a stream's agent is now: the session it is on and its status; ok is false when its machine
// no longer lists it.
func (s *Server) apiNow(org, id string) (a agentapi.Agent, session string, ok bool, err error) {
	list, ids, err := s.store.APIAgents(org)
	if err != nil {
		return a, "", false, err
	}
	for _, a := range list {
		if ids[a.ID] == id {
			_, session, _ := agentapi.SplitID(a.ID)
			return a, session, true, nil
		}
	}
	return a, "", false, nil
}

// streamEvents writes an agent's events as they happen until the caller goes away, the agent ends, or the key
// stops working. fresh starts from now rather than from in.
func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request, c apiCaller, a agentapi.Agent, in agentapi.LocalEvents, cleared, fresh bool) {
	id, key := r.PathValue("id"), bearer(r)
	if fresh {
		at, perr := s.machineEvents(r.Context(), c.org, a.Machine, agentapi.LocalEvents{ID: in.ID, Limit: 1, Origin: in.Origin})
		if perr != nil {
			apiFail(w, perr)
			return
		}
		in.After, in.FromStart = at.Next, at.Next == 0
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	write := func(text string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if _, err := w.Write([]byte(text)); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	tell := func(id, kind string, data any) bool {
		raw, _ := json.Marshal(data)
		text := "event: " + kind + "\ndata: " + string(raw) + "\n\n"
		if id != "" {
			text = "id: " + id + "\n" + text
		}
		return write(text)
	}
	status := ""
	tellStatus := func(now string) bool {
		if now == status {
			return true
		}
		status = now
		return tell("", "status", map[string]string{"status": now})
	}
	if cleared && !tell("", "cleared", struct{}{}) || !tellStatus(apiStatus(a.Status)) {
		return
	}

	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	type answer struct {
		out     agentapi.EventsResult
		perr    *agentapi.Error
		session string
	}
	answers := make(chan answer, 1)
	var cancel context.CancelFunc
	ask := func(delay time.Duration) {
		var asked context.Context
		asked, cancel = context.WithCancel(ctx)
		in, machine := in, a.Machine
		in.WaitMS = int(apiEventsWait.Milliseconds())
		go func() {
			select {
			case <-time.After(delay):
			case <-asked.Done():
			}
			out, perr := s.machineEvents(asked, c.org, machine, in)
			select {
			case answers <- answer{out, perr, in.ID}:
			case <-ctx.Done():
			}
		}()
	}
	ask(0)
	defer func() { cancel() }()
	look, beat, keyAt, seen := time.NewTicker(apiLook), time.NewTicker(apiEventsWait), time.Now(), time.Now()
	defer look.Stop()
	defer beat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-beat.C:
			if !write(": still here\n\n") {
				return
			}
		case got := <-answers:
			cancel()
			if got.session != in.ID {
				ask(0) // it was on its last session: this one is read from its start
				continue
			}
			for _, e := range got.out.Events {
				if !tell(eventID(got.session, e.Seq), e.Type, apiAgentEvent{ID: eventID(got.session, e.Seq), Event: e}) {
					return
				}
			}
			delay := time.Duration(0)
			if got.perr != nil {
				if got.perr.Code == "unsupported" {
					return
				}
				delay = apiLook // offline, or restarting: the status says so, and it may be back
			} else if got.out.Next > 0 {
				in.After, in.FromStart = got.out.Next, false
			}
			ask(delay)
		case <-look.C:
			if time.Since(keyAt) > apiKeyLook {
				if c.key == "" {
					u, ok, _ := s.webSessionOf(w, r)
					if !ok || u.user == nil || u.user.ID != c.user || s.store.Role(c.org, c.user) == "" {
						return
					}
				} else if _, ok, err := s.store.apiKey(key); err == nil && !ok {
					return
				}
				keyAt = time.Now()
			}
			now, session, ok, err := s.apiNow(c.org, id)
			switch {
			case err != nil:
			case !ok:
				if time.Since(seen) > apiEndedAfter {
					tellStatus("ended")
					return
				}
			default:
				seen = time.Now()
				if session != in.ID {
					in.ID, in.After, in.FromStart = session, 0, true
					cancel()
					if !tell("", "cleared", struct{}{}) {
						return
					}
				}
				if !tellStatus(apiStatus(now.Status)) {
					return
				}
			}
		}
	}
}

// apiStatus is an agent's status in the API's words.
func apiStatus(status string) string {
	if slices.Contains(apiStatuses, status) {
		return status
	}
	return agentapi.StatusUnknown
}

// handleAgentEvents is `cdrop read --full` and `--follow`: an agent's events, as the API has them, for a
// machine of the org.
func (s *Server) handleAgentEvents(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in agentapi.LocalEvents
	if !decode(w, r, &in) {
		return
	}
	_, machine, session, err := s.resolveAgent(c.org, in.ID)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	in.ID = session
	// Who asks is the server's to say, whatever the call says.
	in.Origin = &agentapi.Origin{Machine: c.machine, SameOwner: s.store.SameOwner(c.org, c.machine, machine)}
	if in.Limit < 1 || in.Limit > agentapi.MaxEvents {
		in.Limit = agentapi.MaxEvents
	}
	in.WaitMS = max(0, min(in.WaitMS, int(apiEventsWait.Milliseconds())))
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(apiEventsWait + time.Minute))
	out, perr := s.machineEvents(r.Context(), c.org, machine, in)
	if perr != nil {
		fail(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
