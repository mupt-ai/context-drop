package chief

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
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/sandbox"
)

// A chief's tools run here, not in its host: the host's tools each call /chief/tool with the credential
// of the machine the chief runs on, and the server checks every call against what the chief was given
// before it does anything. The host never holds a key but the model's: its computer is reached from
// here, with the server's or the org's E2B key.

// tool is one call of a tool, as the host sends it.
type tool struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

func (e *Ext) handleTool(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !pool.IsChiefMachine(c.Machine) {
		extensions.WriteError(w, http.StatusForbidden, "forbidden", "only a chief of staff calls its tools")
		return
	}
	name := strings.TrimPrefix(c.Machine, pool.ChiefPrefix)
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
	text, err := e.call(r.Context(), r.Header.Get("Authorization"), c.Org, ch, in)
	if err != nil {
		extensions.WriteError(w, http.StatusUnprocessableEntity, "tool", err.Error())
		return
	}
	extensions.WriteJSON(w, http.StatusOK, map[string]string{"text": text})
}

// call runs one tool call for a chief. auth is the chief's own credential, for the calls it makes to the
// server as the chief.
func (e *Ext) call(ctx context.Context, auth, org string, ch chief, in tool) (string, error) {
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
	case "list_agents", "read_agent", "ask_agent", "agent_messages":
		return e.host.CallTool(ctx, org, e.toolCaller(org, ch), in.Tool, in.Args)
	case "message_agent":
		args, _ := json.Marshal(map[string]any{"id": a.ID, "text": a.Text, "wait_seconds": 0})
		if _, err := e.host.CallTool(ctx, org, e.toolCaller(org, ch), "send_to_agent", args); err != nil {
			return "", err
		}
		return "Delivered to " + a.ID + ". What it sends back comes to you as a message.", nil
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
	case "bash":
		return e.bash(ctx, org, ch, a.Command, a.Cwd, a.Timeout)
	case "read_file":
		return e.readFile(ctx, org, ch, a.Path)
	case "write_file":
		return e.writeFile(ctx, org, ch, a.Path, a.Content)
	}
	return "", fmt.Errorf("no tool named %s", in.Tool)
}

// toolCaller is a chief as the org's tools know it: the machines it was given, whom it speaks for, and
// whether it messages agents.
func (e *Ext) toolCaller(org string, ch chief) extensions.ToolCaller {
	send := ch.has("message_agent")
	tc := extensions.ToolCaller{Name: ch.Name, ReplyTo: AgentID(org, ch.Name), Access: "read"}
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

// server makes a call to the org server as the chief.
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

// sent says where a message went, so the next one can go to the same thread.
func sent(res pool.SendResponse) (string, error) {
	if len(res.Results) == 0 {
		return "sent", nil
	}
	r := res.Results[0]
	if r.Error != nil {
		return "", errors.New(r.Error.Message)
	}
	if m := slackRef.FindStringSubmatch(r.ID); m != nil {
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

// ── its computer ────────────────────────────────────────────────────────────

const (
	// boxIdle is how long a chief's computer runs with nothing to do before E2B pauses it; its files are
	// kept, and the next call resumes it.
	boxIdle = 10 * time.Minute
	// bashDefault and bashMax bound one command; boxOut is how much of each of its outputs is kept, and
	// fileMax how much of a file read_file returns.
	bashDefault = 2 * time.Minute
	bashMax     = 10 * time.Minute
	boxOut      = 30_000
	fileMax     = 100_000
)

var boxLocks sync.Map // one lock per chief, so two calls do not both make it a computer

// computer returns a chief's computer, running: resumed when E2B paused it, and made when it has none
// or E2B lost it. note says so when its files from before are gone.
func (e *Ext) computer(ctx context.Context, org string, ch chief) (*sandbox.E2B, sandbox.Box, string, error) {
	mu, _ := boxLocks.LoadOrStore(runnerKey(org, ch.Name), &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	acct, err := e.e2b(ch)
	if err != nil {
		return nil, sandbox.Box{}, "", err
	}
	cur, err := e.get(org, ch.Name)
	if err != nil {
		return nil, sandbox.Box{}, "", err
	}
	note := ""
	if cur.Box != "" {
		b, err := acct.Connect(ctx, cur.Box, boxIdle)
		if err == nil {
			return acct, b, "", nil
		}
		if !errors.Is(err, sandbox.ErrGone) {
			return nil, sandbox.Box{}, "", fmt.Errorf("your computer did not start: %v", err)
		}
		note = "(Your computer was gone, so this is a new one: files from before are lost.)\n"
	}
	b, err := acct.Create(ctx, boxIdle, map[string]string{"context-drop-org": org, "context-drop-chief": ch.Name})
	if err != nil {
		return nil, sandbox.Box{}, "", fmt.Errorf("you have no computer: %v", err)
	}
	if err := e.update(org, ch.Name, func(c *chief) error { c.Box = b.ID; return nil }); err != nil {
		_ = acct.Kill(context.Background(), b.ID)
		return nil, sandbox.Box{}, "", err
	}
	e.forget(org)
	e.host.Log().Info("chief: made its computer", "org", org, "chief", ch.Name, "box", b.ID)
	return acct, b, note, nil
}

// onComputer runs fn on a chief's computer, once more after resuming it when E2B paused it in between.
func (e *Ext) onComputer(ctx context.Context, org string, ch chief, fn func(*sandbox.E2B, sandbox.Box) error) (string, error) {
	acct, b, note, err := e.computer(ctx, org, ch)
	if err != nil {
		return "", err
	}
	err = fn(acct, b)
	if errors.Is(err, sandbox.ErrNotRunning) {
		if acct, b, note, err = e.computer(ctx, org, ch); err == nil {
			err = fn(acct, b)
		}
	}
	return note, err
}

func (e *Ext) bash(ctx context.Context, org string, ch chief, command, cwd string, seconds int) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", errors.New("the command is empty")
	}
	limit := bashDefault
	if seconds > 0 {
		limit = min(time.Duration(seconds)*time.Second, bashMax)
	}
	var res sandbox.Result
	var runErr error
	note, err := e.onComputer(ctx, org, ch, func(acct *sandbox.E2B, b sandbox.Box) error {
		rctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		res, runErr = acct.Run(rctx, b, command, cwd, nil, boxOut)
		if errors.Is(runErr, sandbox.ErrNotRunning) {
			return runErr
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString(note)
	if res.Stdout != "" {
		out.WriteString(res.Stdout)
		if !strings.HasSuffix(res.Stdout, "\n") {
			out.WriteString("\n")
		}
	}
	if res.Stderr != "" {
		out.WriteString("stderr:\n" + res.Stderr)
		if !strings.HasSuffix(res.Stderr, "\n") {
			out.WriteString("\n")
		}
	}
	if res.Truncated {
		fmt.Fprintf(&out, "(only the last %d bytes of each output are kept)\n", boxOut)
	}
	if runErr != nil {
		fmt.Fprintf(&out, "(stopped: %v)\n", runErr)
	} else {
		fmt.Fprintf(&out, "exit code %d\n", res.ExitCode)
	}
	return out.String(), nil
}

func (e *Ext) readFile(ctx context.Context, org string, ch chief, path string) (string, error) {
	var data []byte
	var readErr error
	note, err := e.onComputer(ctx, org, ch, func(acct *sandbox.E2B, b sandbox.Box) error {
		data, readErr = acct.ReadFile(ctx, b, path, fileMax)
		if errors.Is(readErr, sandbox.ErrNotRunning) {
			return readErr
		}
		return nil
	})
	switch {
	case err != nil:
		return "", err
	case errors.Is(readErr, sandbox.ErrTooLarge):
		return fmt.Sprintf("%s%s\n(the file goes on past %d bytes; read the rest with bash)", note, data, fileMax), nil
	case readErr != nil:
		return "", readErr
	}
	return note + string(data), nil
}

func (e *Ext) writeFile(ctx context.Context, org string, ch chief, path, content string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("the path is empty")
	}
	note, err := e.onComputer(ctx, org, ch, func(acct *sandbox.E2B, b sandbox.Box) error {
		return acct.WriteFile(ctx, b, path, []byte(content))
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%swrote %d bytes to %s", note, len(content), path), nil
}
