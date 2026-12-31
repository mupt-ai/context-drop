package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// steerServer is a Codex app-server whose thread runs the turns in turns,
// newest first, one per thread/turns/list; steer answers turn/steer.
type steerServer struct {
	turns   []string // "id status"
	steer   func(expected string) string
	steered []string
	answers [][]byte
	// failWrite makes turn/steer fail before it leaves, as a dropped connection would.
	failWrite bool
}

func (f *steerServer) Send(line []byte) error {
	var req struct {
		ID     int            `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(line, &req); err != nil {
		return err
	}
	answer := func(body string) { f.answers = append(f.answers, []byte(fmt.Sprintf(`{"id":%d,%s}`, req.ID, body))) }
	switch req.Method {
	case "initialize":
		answer(`"result":{}`)
	case "thread/turns/list":
		id, status, _ := strings.Cut(f.turns[0], " ")
		if len(f.turns) > 1 {
			f.turns = f.turns[1:]
		}
		answer(fmt.Sprintf(`"result":{"data":[{"id":%q,"status":%q}]}`, id, status))
	case "turn/steer":
		expected := req.Params["expectedTurnId"].(string)
		f.steered = append(f.steered, expected)
		if body := f.steer(expected); body != "" {
			answer(body)
		}
	}
	return nil
}

func (f *steerServer) Recv() ([]byte, error) {
	if len(f.answers) == 0 {
		return nil, io.EOF
	}
	line := f.answers[0]
	f.answers = f.answers[1:]
	return line, nil
}

func (f *steerServer) Close() error { return nil }

func TestCodexSendSteersABusyTurnAndElseQueues(t *testing.T) {
	ok := func(id string) string { return `"result":{"turnId":"` + id + `"}` }
	for name, tc := range map[string]struct {
		turns   []string
		steer   func(string) string
		steered string // turn IDs steered
		queued  bool
		err     bool
		unsent  bool // the steer fails to send at all
	}{
		"busy":   {turns: []string{"t1 inProgress"}, steer: ok, steered: "t1"},
		"idle":   {turns: []string{"t1 completed"}, steer: ok, queued: true},
		"review": {turns: []string{"t1 inProgress"}, steer: func(string) string { return `"error":{"code":-32600,"message":"activeTurnNotSteerable"}` }, steered: "t1", queued: true},
		// The turn ends and the next starts between reading it and steering it.
		"next turn": {turns: []string{"t1 inProgress", "t2 inProgress"}, steer: func(id string) string {
			if id == "t1" {
				return `"error":{"code":-32600,"message":"expected active turn id ` + "`t1`" + ` but found ` + "`t2`" + `"}`
			}
			return ok(id)
		}, steered: "t1,t2"},
		"turn ended": {turns: []string{"t1 inProgress", "t1 completed"}, steer: func(string) string {
			return `"error":{"code":-32600,"message":"expected active turn id ` + "`t1`" + ` but found none"}`
		}, steered: "t1", queued: true},
		// Steered but no answer: it may have landed, so it is not sent twice.
		"lost answer": {turns: []string{"t1 inProgress"}, steer: func(string) string { return "" }, steered: "t1", err: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			server := &steerServer{turns: tc.turns, steer: tc.steer, failWrite: tc.unsent}
			env := h.env()
			env.CodexServer = func(context.Context, string, string, string) (Dialog, error) { return server, nil }
			sent, err := codexProvider{}.Send(context.Background(), env, Session{Agent: agentapi.Codex, NativeID: "th"}, "hi", SendOptions{})
			if (err != nil) != tc.err {
				t.Fatalf("err = %v", err)
			}
			var want Delivery
			if !tc.err {
				want = Delivery{Method: agentapi.DeliveryCodexSteer}
				if tc.queued {
					want = Delivery{Method: agentapi.DeliveryCodexQueue, FallbackReason: agentapi.FallbackCodexSteerUnavailable}
				}
			}
			if sent != want {
				t.Fatalf("reported %+v, want %+v", sent, want)
			}
			if got := strings.Join(server.steered, ","); got != tc.steered {
				t.Fatalf("steered %q, want %q", got, tc.steered)
			}
			if queued := len(h.commands) > 0; queued != tc.queued {
				t.Fatalf("queued = %v (%q)", queued, ranAll(h))
			}
		})
	}
}
