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

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/corehost"
)

// A hire's tools run here, and the server checks every call against what the hire was given before it
// does anything. The hire itself never holds a key.

// tool is one call of a tool, as the worker sends it.
type tool struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
	// Turn is the message the call was made for, and Scope the conversation it was made in (see hire.inputScope).
	Turn  string `json:"turn,omitempty"`
	Scope string `json:"scope,omitempty"`
	// Seen lists steered message IDs already placed in the model's context for this turn.
	// Non-nil (including empty) when reported by the worker.
	Seen []string `json:"seen,omitempty"`
}

// maxToolBody fits a hire's send tool call carrying up to 10 MB of base64-encoded web attachments (~13.33 MB).
const maxToolBody = 16 << 20

const deferSendText = "A newer message from this conversation arrived before this send ran. Nothing was sent. Read the follow-up message next and send one consolidated reply."

// agentOf is the hire a call by its worker is made as; when it is none's, it has answered.
func (e *Ext) agentOf(w http.ResponseWriter, r *http.Request, c sdk.Caller) (hire, bool) {
	if !pool.IsAgentMachine(c.Machine) {
		sdk.WriteError(w, http.StatusForbidden, "forbidden", "only a hire's own worker calls this")
		return hire{}, false
	}
	a, err := e.get(c.Org, strings.TrimPrefix(c.Machine, pool.AgentPrefix))
	switch {
	case err == nil && a.hosts(r.Header.Get("Authorization")):
		return a, true
	case err == nil, errors.Is(err, errNoAgent):
		sdk.WriteError(w, http.StatusNotFound, "not_found", errNoAgent.Error())
	default:
		sdk.WriteError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
	}
	return hire{}, false
}

func (e *Ext) handleTool(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	ch, ok := e.agentOf(w, r, c)
	if !ok {
		return
	}
	var in tool
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxToolBody)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			sdk.WriteError(w, http.StatusRequestEntityTooLarge, "too_large", "tool request too large")
			return
		}
		sdk.WriteError(w, http.StatusBadRequest, "bad_request", "invalid JSON: "+err.Error())
		return
	}
	if len(in.Args) == 0 || string(in.Args) == "null" {
		in.Args = json.RawMessage("{}")
	}
	j := ch.turnJob()
	if in.Scope == "" || in.Turn == "" || j == nil || j.ID != in.Turn || j.Scope != in.Scope || !ch.turnScopeValid(*j) {
		sdk.WriteError(w, http.StatusForbidden, "forbidden", "the input no longer owns this tool context")
		return
	}
	if !e.agentHas(r.Context(), c.Org, ch, in.Tool) && (in.Tool != sendTool || len(e.sendsTo(r.Context(), c.Org, ch)) == 0) {
		sdk.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("you were not given %s", in.Tool))
		return
	}
	if ok, err := e.mayGoOn(c.Org, ch, *j); err != nil || !ok {
		sdk.WriteError(w, http.StatusForbidden, "forbidden", "could not verify that the sender may still have this done")
		return
	}
	if in.Tool == sendTool {
		// Re-read authoritative state right before CallTool so any runner.Send committed before this read
		// defers a stale outbound send. A follow-up committed after this read (or during external delivery)
		// is not intercepted here and instead steers into the next boundary or runs as its own turn.
		fresh, err := e.get(c.Org, ch.Name)
		if err != nil {
			sdk.WriteError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
			return
		}
		fj := fresh.turnJob()
		if !fresh.hosts(r.Header.Get("Authorization")) || fj == nil || fj.ID != in.Turn || fj.Scope != in.Scope || !fresh.turnScopeValid(*fj) {
			sdk.WriteError(w, http.StatusForbidden, "forbidden", "the input no longer owns this tool context")
			return
		}
		if pending := fresh.unseenSteers(in.Seen); len(pending) > 0 {
			sdk.WriteJSON(w, http.StatusOK, map[string]any{
				"text":     deferSendText,
				"deferred": true,
				"pending":  pending,
			})
			return
		}
	}
	// A tool may wait on a machine for longer than the server gives a request to answer: an ask, a
	// message waiting on its reply, a start. Cut off, the agent would never hear what came of it.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(e.host.ToolWait()))
	text, err := e.call(r.Context(), r.Header.Get("Authorization"), c.Org, ch, in)
	if err != nil {
		sdk.WriteError(w, http.StatusUnprocessableEntity, "tool", err.Error())
		return
	}
	sdk.WriteJSON(w, http.StatusOK, map[string]string{"text": text})
}

// call runs one tool call for a hire. auth is the hire's own credential, for the calls it makes to the
// server as the hire.
func (e *Ext) call(ctx context.Context, auth, org string, ch hire, in tool) (string, error) {
	var a struct {
		To    string          `json:"to"`
		Text  string          `json:"text"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	// Core tools decode into a; extension tools pass raw in.Args straight through the registry.
	_ = json.Unmarshal(in.Args, &a)
	server := func(path string, body, out any) error { return e.server(ctx, auth, org, path, body, out) }
	// What it sends names it by its session; the server puts its machine in front.
	me := ch.session(org)
	j := ch.turnJob()
	updateTurn := func(ctx context.Context, fn func(*hire, job) error) error {
		return e.updateInbox(ctx, org, ch.Name, func(c *hire) error {
			now := c.turnJob()
			if now == nil || now.ID != j.ID || now.Scope != j.Scope || !c.turnScopeValid(*now) || !c.hosts(auth) {
				return errNoAgent
			}
			return fn(c, c.delegationInput(*now, in.Seen))
		})
	}

	switch in.Tool {
	case requestMachineAccess:
		return e.toolMachineAccess(ctx, org, ch, in)
	case "members", "read_agent", "peek_pane", "send_keys", "ask_agent", "agent_messages", "start_agent", "stop_agent", "list_sessions", "list_machines":
		if in.Tool == "start_agent" && j != nil && j.Direct && j.Address != "" {
			ctx = context.WithValue(ctx, corehost.StartedAgentKey{}, corehost.StartedAgent(func(agent, source string) error {
				return updateTurn(context.Background(), func(c *hire, now job) error {
					c.delegate(now, agent, source)
					return nil
				})
			}))
		}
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
	case sendTool:
		if to := strings.TrimSpace(a.To); strings.HasPrefix(to, "web:") {
			if !ch.allowsWebAddress(to) {
				return "", errors.New("only a website turn can reply to its web address")
			}
			if err := e.reserveWebReply(ctx, org, auth, ch, to); err != nil {
				return "", err
			}
		}
		caller := e.toolCaller(org, ch)
		caller.Sends = e.sendsTo(ctx, org, ch)
		if j != nil {
			ctx = context.WithValue(ctx, corehost.AgentReplyKey{}, corehost.AgentReply(func(agent string) (string, error) {
				var route string
				err := updateTurn(ctx, func(c *hire, now job) error {
					var err error
					route, err = c.followUp(now, agent)
					if err == nil && route == "" {
						return errNoChange
					}
					return err
				})
				return route, err
			}))
		}
		return e.host.CallTool(ctx, org, caller, sendTool, in.Args)
	case appTool:
		return e.appReply(ctx, auth, org, ch, a.Text)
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
	}
	caller := sdk.NewCaller(org, hireapi.Machine(ch.Name), "", nil)
	caller.OriginHost = hostOf(auth)
	caller.ReplyTo = ch.id(org)
	caller.Requester = e.toolCaller(org, ch).Requester
	return e.host.CallExtensionTool(ctx, org, caller, in.Tool, in.Args)
}

// allowsWebAddress reports whether the active turn may reply to a web: message address:
// website turns may reply to web: messages verified by webReply for the requester and hire,
// callbacks have only their own destination and exact replies interrupted in this scope.
func (c hire) allowsWebAddress(to string) bool {
	j := c.turnJob()
	if j == nil {
		return false
	}
	if j.Callback != "" {
		return j.Address != "" && to == j.Address || j.Direct && j.Scope != "" && j.Scope == j.CallbackScope && slices.Contains(j.InterruptedWeb, to)
	}
	return j.Sender == "website"
}

// Only server-bound sources and delegated return addresses determine the
// default app. A message body cannot supply a destination.
func (j job) originApp() string {
	// Sender-paid jobs queued before SourceApp could only come from the console.
	if j.SourceApp == "web" || j.Sender == "website" || (j.SourceApp == "" && j.Grant != nil) {
		return "console"
	}
	if j.SourceApp != "" {
		return j.SourceApp
	}
	if rest, ok := strings.CutPrefix(j.Sender, "extension/"); ok {
		app, _, _ := strings.Cut(rest, "/")
		return app
	}
	if j.Address == "console" || strings.HasPrefix(j.Address, "web:") {
		return "console"
	}
	if j.Callback != "" {
		if app, _, ok := strings.Cut(j.Address, ":"); ok {
			return app
		}
	}
	return ""
}

// toolCaller is a hire as the org's tools know it: the machines it was given, and whoever sent the message it is on, as the
// server bound them to the turn. On a message from nobody the server knows, it acts for nobody.
func (e *Ext) toolCaller(org string, ch hire) sdk.ToolCaller {
	tc := sdk.ToolCaller{Name: ch.Name, ReplyTo: ch.id(org), ByName: ch.Session == ""}
	machines := ch.Machines
	if j := ch.turnJob(); j != nil {
		tc.OriginApp = j.originApp()
		tc.Requester, tc.Keyed, tc.Turn = j.Requester, j.OrgKey != "", j.ID
		if j.TurnAccess != nil {
			machines = j.TurnAccess.Machines
		}
	}
	if !slices.Contains(machines, hireapi.All) {
		tc.Machines = append([]string{}, machines...)
	}
	return tc
}

// liveToolCaller is a hire as the console sees its live configured machine access, unbound to any in-flight turn.
func (e *Ext) liveToolCaller(org string, ch hire) sdk.ToolCaller {
	tc := sdk.ToolCaller{Name: ch.Name, ReplyTo: ch.id(org), ByName: ch.Session == ""}
	if !slices.Contains(ch.Machines, hireapi.All) {
		tc.Machines = append([]string{}, ch.Machines...)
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
	c, err := e.byID(org, id)
	if err != nil || !c.has("start_agent") {
		return false
	}
	return slices.Contains(c.Machines, hireapi.All) || slices.Contains(c.Machines, machine)
}
