package persistent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// A persistent agent's tools run here, and the server checks every call against what the persistent agent was given before it
// does anything. Its computer is reached from here, with the server's or the org's E2B key; the persistent agent
// itself never holds a key.

// tool is one call of a tool, as the host sends it.
type tool struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

func (e *Ext) handleTool(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !pool.IsAgentMachine(c.Machine) {
		extensions.WriteError(w, http.StatusForbidden, "forbidden", "only a persistent agent calls its tools")
		return
	}
	name := strings.TrimPrefix(c.Machine, pool.AgentPrefix)
	ch, err := e.get(c.Org, name)
	if err != nil {
		extensions.WriteError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	var in tool
	if !extensions.Decode(w, r, &in) {
		return
	}
	if len(in.Args) == 0 || string(in.Args) == "null" {
		in.Args = json.RawMessage("{}")
	}
	if !ch.has(in.Tool) {
		extensions.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("you were not given %s", in.Tool))
		return
	}
	// A tool may wait on a machine for longer than the server gives a request to answer: an ask, a
	// message waiting on its reply, a start. Cut off, the agent would never hear what came of it.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(e.host.ToolWait()))
	text, err := e.call(r.Context(), r.Header.Get("Authorization"), c.Org, ch, in)
	if err != nil {
		extensions.WriteError(w, http.StatusUnprocessableEntity, "tool", err.Error())
		return
	}
	extensions.WriteJSON(w, http.StatusOK, map[string]string{"text": text})
}

// call runs one tool call for a persistent agent. auth is the persistent agent's own credential, for the calls it makes to the
// server as the persistent agent.
func (e *Ext) call(ctx context.Context, auth, org string, ch persistent, in tool) (string, error) {
	var a struct {
		ID       string          `json:"id"`
		Text     string          `json:"text"`
		Question string          `json:"question"`
		To       string          `json:"to"`
		Thread   string          `json:"thread"`
		Channel  string          `json:"channel"`
		Limit    int             `json:"limit"`
		Issue    string          `json:"issue"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
		Command  string          `json:"command"`
		Timeout  int             `json:"timeout_seconds"`
		Cwd      string          `json:"cwd"`
		Path     string          `json:"path"`
		Content  string          `json:"content"`
	}
	if err := json.Unmarshal(in.Args, &a); err != nil {
		return "", fmt.Errorf("the arguments are not what %s takes: %v", in.Tool, err)
	}
	server := func(path string, body, out any) error { return e.server(ctx, auth, org, path, body, out) }
	// What it sends names it by its session; the server puts its machine in front.
	me := Session(org, ch.Name)
	switch in.Tool {
	case "list_agents", "read_agent", "ask_agent", "agent_messages", "start_agent", "stop_agent", "list_sessions":
		return e.host.CallTool(ctx, org, e.toolCaller(org, ch), in.Tool, in.Args)
	case "message_agent":
		id := strings.TrimSpace(a.ID)
		if !strings.Contains(id, "/") && id != "" {
			// A persistent agent goes by its name too.
			id = AgentID(org, strings.TrimPrefix(id, pool.AgentPrefix))
		}
		if machine, _, ok := pool.SplitID(id); ok && pool.IsAgentMachine(machine) {
			return e.messagePeer(ctx, org, ch, id, a.Text)
		}
		args, _ := json.Marshal(map[string]any{"id": id, "text": a.Text, "wait_seconds": 0})
		if _, err := e.host.CallTool(ctx, org, e.toolCaller(org, ch), "send_to_agent", args); err != nil {
			return "", err
		}
		return "Delivered to " + id + ". What it sends back comes to you as a message.", nil
	case "message_slack":
		target, err := slackTarget(a.To, a.Thread)
		if err != nil {
			return "", err
		}
		var res pool.SendResponse
		if err := server("send", map[string]any{"to": target, "text": a.Text, "agent": me}, &res); err != nil {
			return "", err
		}
		return sent(res)
	case "read_slack":
		target, err := slackTarget(a.Channel, a.Thread)
		if err != nil {
			return "", err
		}
		var res pool.SlackReadResult
		if err := server("slack/read", map[string]any{"target": target, "limit": max(a.Limit, 0)}, &res); err != nil {
			return "", err
		}
		return slackLines(res), nil
	case "message_linear":
		var res pool.SendResponse
		if err := server("send", map[string]any{"to": "linear:" + strings.TrimPrefix(strings.TrimSpace(a.Issue), "linear:"), "text": a.Text, "agent": me}, &res); err != nil {
			return "", err
		}
		return sent(res)
	case "read_linear":
		var res json.RawMessage
		if err := server("linear/read", map[string]any{"target": "linear:" + strings.TrimPrefix(strings.TrimSpace(a.Issue), "linear:"), "limit": a.Limit}, &res); err != nil {
			return "", err
		}
		return pretty(res), nil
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
		// These run on the persistent agent's computer, which the worker reaches itself (worker.go).
		return "", errors.New("your computer is not reached through the server")
	}
	return "", fmt.Errorf("no tool named %s", in.Tool)
}

// messagePeer sends another of the org's persistent agents a message. Everything about it but the text
// comes from the message the sender is working on: how many messages between persistent agents led to
// it, which ends the exchange at maxHops, and whether it answers the one the recipient sent, which a
// recipient that hears only its person takes once (runner.admits). The sender learns nothing of a
// recipient that does not take its messages, not even that it is there.
func (e *Ext) messagePeer(ctx context.Context, org string, ch persistent, id, text string) (string, error) {
	if id == AgentID(org, ch.Name) {
		return "", errors.New("that is you")
	}
	if len(text) > maxPeerText {
		return "", fmt.Errorf("the message is %d bytes, and one to a persistent agent may be %d at most", len(text), maxPeerText)
	}
	chain := &pool.AgentChain{Ref: newID(), Hops: 1}
	if len(ch.Pending) > 0 {
		cur := ch.Pending[0]
		chain.Hops = cur.Hops + 1
		if cur.From == id {
			chain.Answers = cur.Ref
		}
	}
	if chain.Hops > maxHops {
		return "", fmt.Errorf("persistent agents have sent each other %d messages over this already, which is the most they may: "+
			"tell whoever started it what came of it instead", maxHops)
	}
	// Noted before it is sent, so an answer that comes at once finds it.
	await := chain.Hops < maxHops
	if await {
		if err := e.update(org, ch.Name, func(c *persistent) error {
			c.await(chain.Ref, id, time.Now(), e.replyWithin())
			return nil
		}); err != nil {
			return "", err
		}
	}
	tc := e.toolCaller(org, ch)
	tc.Chain = chain
	args, _ := json.Marshal(map[string]any{"id": id, "text": text})
	if _, err := e.host.CallTool(ctx, org, tc, "send_to_agent", args); err != nil {
		if await {
			_ = e.update(org, ch.Name, func(c *persistent) error {
				c.answered(chain.Ref, id, time.Now(), 0)
				return nil
			})
		}
		var perr *pool.Error
		if errors.As(err, &perr) && (perr.Code == "forbidden" || perr.Code == "not_found" || perr.Code == "offline") {
			return "", fmt.Errorf("%s did not take the message: no persistent agent by that name takes messages from you, or it is not running right now", id)
		}
		return "", err
	}
	if !await {
		return "Delivered to " + id + ". That was the last message persistent agents may send each other over this, so no answer will come.", nil
	}
	return "Delivered to " + id + ". What it sends back comes to you as a message.", nil
}

// toolCaller is a persistent agent as the org's tools know it: the machines it was given, whom it speaks for, and
// whether it messages agents.
func (e *Ext) toolCaller(org string, ch persistent) extensions.ToolCaller {
	send := ch.has("message_agent")
	tc := extensions.ToolCaller{Name: ch.Name, ReplyTo: AgentID(org, ch.Name), Access: "read", Starts: ch.has("start_agent") || ch.has("stop_agent")}
	if send {
		tc.Access = "send"
	}
	if ch.Personal {
		// It speaks for its person: the machines they added take its messages as theirs.
		tc.UserID, tc.For = ch.Owner, ch.OwnerName
		tc.Mine = ch.Machines == nil
	} else {
		tc.Machine = Machine(ch.Name)
	}
	if ch.Machines != nil && !slices.Contains(ch.Machines, All) {
		tc.Machines = slices.Clone(ch.Machines)
	}
	return tc
}

// server makes a call to the org server as the persistent agent.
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

var (
	slackChannel = regexp.MustCompile(`^[CGD][A-Z0-9]{6,}$`)
	slackUser    = regexp.MustCompile(`^[UW][A-Z0-9]{6,}$`)
	slackRef     = regexp.MustCompile(`^slack:([^/]+)(?:/(.+))?$`)
)

// slackTarget turns what message_slack and read_slack are given into a send target.
func slackTarget(to, thread string) (string, error) {
	to, thread = strings.TrimSpace(to), strings.TrimSpace(thread)
	switch {
	case strings.HasPrefix(to, "slack:"):
		return to, nil
	case slackChannel.MatchString(to) && thread != "":
		return "slack:" + to + "/" + thread, nil
	case slackChannel.MatchString(to):
		return "slack:" + to, nil
	case thread != "":
		return "", fmt.Errorf("a thread needs the channel's ID (like C0123ABCD or D0123ABCD), not %s", to)
	case slackUser.MatchString(to):
		return "@" + to, nil
	case strings.HasPrefix(to, "#"), strings.HasPrefix(to, "@"):
		return to, nil
	}
	return "", fmt.Errorf("%s is not a Slack channel ID, user ID, #channel, or @person", to)
}

// sent says where a message went, so the next one can go to the same conversation.
func sent(res pool.SendResponse) (string, error) {
	if len(res.Results) == 0 {
		return "sent", nil
	}
	r := res.Results[0]
	if r.Error != nil {
		return "", errors.New(r.Error.Message)
	}
	if m := slackRef.FindStringSubmatch(r.ID); m != nil {
		if strings.HasPrefix(m[1], "D") && m[2] != "" && m[2] == r.TS {
			// A post at the top of a DM: the next one goes there too, not into a thread under this one.
			return "sent to channel " + m[1] + ", at the top of the DM", nil
		}
		if m[2] != "" {
			return "sent to channel " + m[1] + ", thread " + m[2], nil
		}
		return "sent to channel " + m[1], nil
	}
	return "sent to " + r.ID, nil
}

func slackLines(res pool.SlackReadResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "channel %s\n", res.Channel)
	if len(res.Messages) == 0 {
		b.WriteString("\n(no messages)")
	}
	for _, m := range res.Messages {
		who := firstOf(m.Name, m.User, "someone")
		if m.Bot {
			who = firstOf(m.Name, "app") + " (app)"
		} else if m.User != "" {
			who += " (" + m.User + ")"
		}
		replies := ""
		if m.Replies > 0 {
			replies = fmt.Sprintf(" [%d replies in thread %s]", m.Replies, firstOf(m.ThreadTS, m.TS))
		}
		fmt.Fprintf(&b, "\nts %s · %s%s\n%s\n", m.TS, who, replies, m.Text)
	}
	return clip(b.String())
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
