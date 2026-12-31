package orgserver

import (
	"bufio"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// Events plays a transcript: each session's messages, in order, one place each.
func (m *workMachine) Events(ctx context.Context, in agentapi.LocalEvents) (agentapi.EventsResult, error) {
	deadline := time.Now().Add(time.Duration(in.WaitMS) * time.Millisecond)
	for {
		m.mu.Lock()
		said := m.said[in.ID]
		m.mu.Unlock()
		out := agentapi.EventsResult{Events: []agentapi.Event{}, Next: in.After}
		from, to := 0, len(said)
		switch {
		case in.Before > 0:
			to = int(in.Before) - 1
			from = max(0, to-in.Limit)
		case in.After > 0 || in.FromStart:
			from = int(in.After)
		default:
			from = max(0, to-in.Limit)
		}
		for i := from; i < to; i++ {
			out.Events = append(out.Events, agentapi.Event{Seq: int64(i + 1), Type: agentapi.EventMessage, From: "self", Text: said[i]})
			out.Next = int64(i + 1)
		}
		out.More = from > 0 && in.After == 0 && !in.FromStart
		if len(out.Events) > 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return out, nil
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (m *workMachine) say(session string, texts ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.said == nil {
		m.said = map[string][]string{}
	}
	m.said[session] = append(m.said[session], texts...)
}

// watching is a stream being read, a line for each event: its kind, and what it says.
type watching struct {
	t     *testing.T
	lines chan string
	stop  func()
}

func (l lab) watch(key, id, after string) *watching {
	l.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", l.srv.URL+"/v1/members/"+id+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "text/event-stream")
	if after != "" {
		req.Header.Set("Last-Event-ID", after)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		l.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		l.t.Fatalf("watch: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	w := &watching{t: l.t, lines: make(chan string, 100), stop: stop}
	l.t.Cleanup(stop)
	go func() {
		defer resp.Body.Close()
		defer close(w.lines)
		kind, id := "", ""
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			field, value, _ := strings.Cut(sc.Text(), ": ")
			switch field {
			case "id":
				id = value
			case "event":
				kind = value
			case "data":
				w.lines <- id + "|" + kind + " " + value
				id = ""
			}
		}
	}()
	return w
}

// want reads the next event, which holds each of parts, and returns its ID.
func (w *watching) want(parts ...string) string {
	w.t.Helper()
	select {
	case line, ok := <-w.lines:
		for _, part := range parts {
			if !ok || !strings.Contains(line, part) {
				w.t.Fatalf("the stream said %q (open %v), want %q", line, ok, parts)
			}
		}
		id, _, _ := strings.Cut(line, "|")
		return id
	case <-time.After(10 * time.Second):
		w.t.Fatalf("the stream said nothing, want %q", parts)
	}
	return ""
}

func (w *watching) ends() {
	w.t.Helper()
	select {
	case line, ok := <-w.lines:
		if ok {
			w.t.Fatalf("the stream went on: %s", line)
		}
	case <-time.After(20 * time.Second):
		w.t.Fatal("the stream did not end")
	}
}

func TestWatchingAnAgent(t *testing.T) {
	l := newLab(t)
	desk := l.work(l.ada, "desk", agentapi.AcceptOrg)
	desk.say("cc-00000001", "one", "two")
	key := l.makeKey(l.ada, "board").Key
	id := l.idOn(key, "desk")
	on := func(session, status string) agentapi.Agent {
		a := named("Fix the tests", status, agent("desk", session, "/app", agentapi.RoleMain, "", ""))
		a.Process = "10-1"
		return a
	}

	// From now on, unless told where from.
	w := l.watch(key, id, "")
	w.want("status", "idle")
	desk.say("cc-00000001", "three")
	third := w.want("message", `"text":"three"`, `"from":"self"`)
	desk.run(on("cc-00000001", "blocked"))
	w.want("status", "blocked")

	// Dropped and picked up again, nothing is missed or said twice.
	w.stop()
	desk.say("cc-00000001", "four")
	w = l.watch(key, id, third)
	w.want("status", "blocked")
	fourth := w.want("message", "four")

	// The agent clears its context: the same agent, and the stream goes on in its new session.
	desk.say("cc-00000002", "fresh")
	desk.run(on("cc-00000002", "working"))
	w.want("cleared")
	seen := w.want("") + w.want("")
	if !strings.HasPrefix(strings.TrimPrefix(seen, ""), "cc-00000002.") {
		t.Errorf("after clearing, the stream has %q", seen)
	}
	w.stop()
	// The new stream opens with the status the server has by then, so wait until that is the latest.
	waitFor(t, "the new session's status", func() bool {
		list := l.apiAgents(key, "")
		return len(list) == 1 && list[0].Status == "working"
	})
	w = l.watch(key, id, fourth)
	w.want("cleared")
	w.want("status")
	w.want("message", "fresh")

	// It ends with its agent.
	desk.run()
	w.want("status", "ended")
	w.ends()
}

func TestAStreamEndsWithItsKey(t *testing.T) {
	l := newLab(t)
	l.work(l.ada, "desk", agentapi.AcceptOrg)
	k := l.makeKey(l.ada, "board")
	w := l.watch(k.Key, l.idOn(k.Key, "desk"), "")
	w.want("status")
	l.ada.call("DELETE", "keys/"+k.ID+"?org=lab", true, nil, nil)
	w.ends()
}

func TestReadingAnAgentsEventsAPageAtATime(t *testing.T) {
	l := newLab(t)
	desk := l.work(l.ada, "desk", agentapi.AcceptOrg)
	desk.say("cc-00000001", "one", "two", "three")
	key := l.makeKey(l.ada, "board").Key
	path := "/v1/members/" + l.idOn(key, "desk") + "/events"
	page := func(query string) (texts string, first string, more bool) {
		t.Helper()
		var out struct {
			Events []struct{ ID, Text string }
			More   bool
		}
		if status, _ := l.get(key, path+query, &out); status != http.StatusOK {
			t.Fatalf("events%s: %d", query, status)
		}
		for _, e := range out.Events {
			texts += e.Text + " "
		}
		if len(out.Events) > 0 {
			first = out.Events[0].ID
		}
		return texts, first, out.More
	}
	texts, second, more := page("?limit=2")
	if texts != "two three " || !more {
		t.Fatalf("the latest page = %s, more %v", texts, more)
	}
	if texts, _, more := page("?limit=2&before=" + second); texts != "one " || more {
		t.Errorf("the page before = %s, more %v", texts, more)
	}
	if texts, _, _ := page("?after=" + second); texts != "three " {
		t.Errorf("what came after = %s", texts)
	}
	for query, want := range map[string]int{"?limit=0": 400, "?limit=x": 400, "?after=41": 400, "?after=" + second + "&before=" + second: 400,
		"?before=cc-0000000f.3": http.StatusGone} {
		if status, _ := l.get(key, path+query, nil); status != want {
			t.Errorf("events%s: %d, want %d", query, status, want)
		}
	}
}
