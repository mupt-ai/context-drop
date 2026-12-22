package hires

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// A hire's tools run here, and the server checks every call against what the hire was given before it
// does anything. Its computer is reached from here, with the server's or the org's E2B key; the hire
// itself never holds a key.

// tool is one call of a tool, as the host sends it.
type tool struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
	// Turn is the message the call was made for; a worker from before it sends none.
	Turn string `json:"turn,omitempty"`
}

func (e *Ext) handleTool(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !pool.IsAgentMachine(c.Machine) {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "only a hire calls its tools")
		return
	}
	ch, err := e.get(c.Org, strings.TrimPrefix(c.Machine, pool.AgentPrefix))
	if err == nil && !ch.hosts(r.Header.Get("Authorization")) {
		err = errNoAgent
	}
	if err != nil {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	var in tool
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if len(in.Args) == 0 || string(in.Args) == "null" {
		in.Args = json.RawMessage("{}")
	}
	if !e.agentHas(r.Context(), c.Org, ch, in.Tool) {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("you were not given %s", in.Tool))
		return
	}
	if j := ch.turnJob(); j != nil {
		if ok, err := e.currentMember(c.Org, *j); err != nil || !ok {
			extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "could not verify the sender's membership")
			return
		}
	}
	// An app's message gives the hire only what its key was given (see api.go).
	if why := ch.mayCallNow(in.Tool, in.Turn); why != "" {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", why)
		return
	}
	// A tool may wait on a machine for longer than the server gives a request to answer: an ask, a
	// message waiting on its reply, a start. Cut off, the agent would never hear what came of it.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(e.host.ToolWait()))
	text, err := e.call(r.Context(), r.Header.Get("Authorization"), c.Org, ch, in)
	if err != nil {
		extensionapi.WriteError(w, http.StatusUnprocessableEntity, "tool", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, map[string]string{"text": text})
}

// call runs one tool call for a hire. auth is the hire's own credential, for the calls it makes to the
// server as the hire.
func (e *Ext) call(ctx context.Context, auth, org string, ch hire, in tool) (string, error) {
	var a struct {
		ID       string          `json:"id"`
		Text     string          `json:"text"`
		Question string          `json:"question"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
	}
	// Core tools decode into a; extension tools pass raw in.Args straight through the registry.
	_ = json.Unmarshal(in.Args, &a)
	server := func(path string, body, out any) error { return e.server(ctx, auth, org, path, body, out) }
	// What it sends names it by its session; the server puts its machine in front.
	me := ch.session(org)

	switch in.Tool {
	case "list_agents", "list_people", "read_agent", "peek_pane", "send_keys", "ask_agent", "agent_messages", "start_agent", "stop_agent", "list_sessions", "list_machines":
		caller := e.toolCaller(org, ch)
		switch in.Tool {
		case "start_agent", "stop_agent", "send_keys":
			caller.Starts = ch.has(in.Tool)
		case "list_sessions":
			caller.Starts = ch.has("start_agent") || ch.has("stop_agent")
		case "list_machines":
			caller.Starts = ch.has("start_agent")
		}
		return e.host.CallTool(ctx, org, caller, in.Tool, in.Args)
	case "message_agent":
		id := strings.TrimSpace(a.ID)
		if machine, _, ok := pool.SplitID(id); pool.IsAgentAddress(id) || ok && pool.IsAgentMachine(machine) {
			return e.messagePeer(ctx, org, ch, id, a.Text)
		}
		args, _ := json.Marshal(map[string]any{"id": id, "text": a.Text, "wait_seconds": 0})
		if _, err := e.host.CallTool(ctx, org, e.toolCaller(org, ch), "send_to_agent", args); err != nil {
			return "", err
		}
		return "Delivered to " + id + ". What it sends back comes to you as a message.", nil
	case appTool:
		return e.appReply(org, ch, a.Text)
	case "list_mods":
		var res json.RawMessage
		if err := server("mods", struct{}{}, &res); err != nil {
			return "", err
		}
		return pretty(res), nil
	case "call_mod":
		input := a.Input
		if len(input) == 0 {
			input = json.RawMessage("{}")
		}
		var res json.RawMessage
		if err := server("mods/"+url.PathEscape(a.Name)+"/call", map[string]any{"input": input, "agent": me}, &res); err != nil {
			return "", err
		}
		return pretty(res), nil
	case "bash", "read", "write", "edit":
		// These run on the hire's computer, which the worker reaches itself (worker.go).
		return "", errors.New("your computer is not reached through the server")
	default:
		if e.host != nil {
			caller := extensionapi.NewCaller(org, Machine(ch.Name), "", nil)
			caller.OriginHost = hostOf(auth)
			caller.ReplyTo = ch.id(org)
			return e.host.CallExtensionTool(ctx, org, caller, in.Tool, in.Args)
		}
	}
	return "", fmt.Errorf("no tool named %s", in.Tool)
}

// messagePeer sends another of the org's hires a message, which it takes or refuses by its
// own rules (runner.admits). The sender learns nothing of a recipient that does not take its messages,
// not even that it is there. A recipient that hears only its person takes none, answers included.
func (e *Ext) messagePeer(ctx context.Context, org string, ch hire, id, text string) (string, error) {
	if id == ch.id(org) || id == Machine(ch.Name) {
		return "", errors.New("that is you")
	}
	if len(text) > maxPeerText {
		return "", fmt.Errorf("the message is %d bytes, and one to a hire may be %d at most", len(text), maxPeerText)
	}
	if n := ch.hops(); n >= maxPeerHops {
		return "", fmt.Errorf("not sent: hires have sent each other %d messages in a row to get here, with no person or other work starting them again, "+
			"and %d is the most. Tell a person what you need from %s, or stop", n, maxPeerHops, id)
	}
	args, _ := json.Marshal(map[string]any{"id": id, "text": text})
	if _, err := e.host.CallTool(ctx, org, e.toolCaller(org, ch), "send_to_agent", args); err != nil {
		var perr *pool.Error
		if errors.As(err, &perr) && (perr.Code == "forbidden" || perr.Code == "not_found" || perr.Code == "offline") {
			return "", fmt.Errorf("%s did not take the message: no hire with that ID takes messages from you, or it is not running right now", id)
		}
		return "", err
	}
	return "Delivered to " + id + ". What it sends back comes to you as a message.", nil
}

// hops is how many messages in a row hires sent each other to reach the work the hire is on: the most of
// the message its turn is on and those handed to that turn since, so a hire's message steered into a
// person's turn does not start the count again.
func (c hire) hops() int {
	n := 0
	for _, j := range c.Pending {
		if j.ID == c.Turn || c.steered(j) {
			n = max(n, j.Hops)
		}
	}
	return n
}

// toolCaller is a hire as the org's tools know it: the machines it was given, whom it speaks for, and
// whether it messages agents.
func (e *Ext) toolCaller(org string, ch hire) extensionapi.ToolCaller {
	send := ch.has("message_agent")
	tc := extensionapi.ToolCaller{Name: ch.Name, ReplyTo: ch.id(org), Access: "read", ByName: ch.Session == ""}
	if send {
		tc.Access = "send"
	}
	if ch.DelegateCreator {
		// It speaks for its person: the machines they added take its messages as theirs.
		tc.UserID, tc.For = ch.Owner, ch.OwnerName
		tc.Mine = slices.Contains(ch.Machines, "mine")
	} else {
		tc.Machine = Machine(ch.Name)
	}
	if !tc.Mine && !slices.Contains(ch.Machines, All) {
		tc.Machines = append([]string{}, ch.Machines...)
	}
	// It works for whoever sent the message it is on, as the server bound them to the turn.
	// Only an existing delegation can supply a fallback requester.
	if j := ch.turnJob(); j != nil {
		tc.Requester = j.Requester
	}
	tc.Hops = ch.hops()
	if tc.Requester == "" && ch.DelegateCreator {
		tc.Requester = ch.Owner
	}
	return tc
}

// server makes a call to the org server as the hire.
func (e *Ext) server(ctx context.Context, auth, org, path string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(e.host.Loopback(), "/")+"/v1/"+url.PathEscape(org)+"/"+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		var fail struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &fail) == nil && fail.Error.Message != "" {
			return errors.New(fail.Error.Message)
		}
		return fmt.Errorf("the server answered %d: %s", res.StatusCode, oneLine(string(data), 300))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// budget is what one tool result may hold; a transcript or a channel can be far longer. The end is kept,
// where the newest is.
const budget = 24_000

func clip(s string) string {
	if len(s) <= budget {
		return s
	}
	return "… (earlier part cut)\n" + s[len(s)-budget:]
}

func pretty(raw json.RawMessage) string {
	var b bytes.Buffer
	if json.Indent(&b, raw, "", " ") != nil {
		return clip(string(raw))
	}
	return clip(b.String())
}

// AllowsStart rechecks durable grants before a deferred machine approval runs.
func (e *Ext) AllowsStart(org, id, machine string) bool {
	name, _, ok := pool.SplitID(id)
	if !ok {
		return false
	}
	c, err := e.get(org, strings.TrimPrefix(name, pool.AgentPrefix))
	if err != nil || c.id(org) != id || !c.has("start_agent") {
		return false
	}
	tc := e.toolCaller(org, c)
	if tc.Mine {
		return tc.UserID != "" && e.host.Owns(org, tc.UserID, machine)
	}
	return tc.Machines == nil || slices.Contains(tc.Machines, machine)
}
