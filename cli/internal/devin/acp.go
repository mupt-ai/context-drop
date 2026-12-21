package devin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// CLI reaches Devin's cloud through the local Devin CLI: `devin acp --cloud` is an Agent Client Protocol
// (ACP) server on its standard input and output that relays to Devin's cloud ACP WebSocket with the login the
// CLI already holds (`devin auth login`). No key reaches Context Drop. Each call runs one short-lived CLI.
type CLI struct {
	// Bin is the devin executable.
	Bin string
	// Env is added to the CLI's environment (KEY=VALUE).
	Env []string
	// Grace is how long a prompt is given to reach Devin's cloud after Devin echoes it, before the CLI is
	// stopped: a session goes on without a client. Zero is two seconds.
	Grace time.Duration
}

var _ Backend = (*CLI)(nil)

// ErrNoCLI reports that the Devin CLI is not there or not signed in.
var ErrNoCLI = errors.New("no Devin CLI login: run `devin auth login`, or `cdrop devin login --org ORG_ID` for an API key")

const (
	acpVersion  = 1
	acpTimeout  = 90 * time.Second
	acpMetaPref = "cognition.ai/"
)

type acpMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// acpConn is one running `devin acp --cloud`.
type acpConn struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	lines  chan acpMessage
	failed chan error
	next   int
	// onUpdate sees every session/update while a call waits for its answer.
	onUpdate func(acpUpdate)
}

// acpUpdate is the part of a session/update Context Drop reads.
type acpUpdate struct {
	SessionID string
	Kind      string
	Text      string
	EventID   string
	Sender    string
	At        time.Time
	URL       string
}

func (c *CLI) bin() string {
	if c.Bin != "" {
		return c.Bin
	}
	return "devin"
}

func (c *CLI) open(ctx context.Context) (*acpConn, error) {
	cmd := exec.CommandContext(ctx, c.bin(), "acp", "--cloud")
	cmd.Dir = os.TempDir()
	if len(c.Env) > 0 {
		cmd.Env = append(os.Environ(), c.Env...)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoCLI
		}
		return nil, err
	}
	conn := &acpConn{cmd: cmd, in: in, lines: make(chan acpMessage, 256), failed: make(chan error, 1)}
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			var m acpMessage
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				conn.lines <- m
			}
		}
		close(conn.lines)
	}()
	if _, err := conn.call(ctx, "initialize", map[string]any{
		"protocolVersion": acpVersion, "clientCapabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "context-drop", "version": "0"},
	}); err != nil {
		conn.close()
		return nil, err
	}
	return conn, nil
}

func (a *acpConn) close() {
	_ = a.in.Close()
	if a.cmd.Process != nil {
		_ = a.cmd.Process.Kill()
	}
	_ = a.cmd.Wait()
}

func (a *acpConn) write(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = a.in.Write(append(data, '\n'))
	return err
}

// call sends a request and waits for its answer, handing every update that arrives meanwhile to onUpdate.
func (a *acpConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	a.next++
	id := a.next
	if err := a.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	return a.await(ctx, func(m acpMessage) (bool, json.RawMessage, error) {
		if string(m.ID) != fmt.Sprint(id) || m.Method != "" {
			return false, nil, nil
		}
		if m.Error != nil {
			return true, nil, fmt.Errorf("devin acp %s: %s (%d)", method, m.Error.Message, m.Error.Code)
		}
		return true, m.Result, nil
	})
}

// await reads messages until done says it has what it waits for. Requests from Devin are refused: this
// client does nothing for them.
func (a *acpConn) await(ctx context.Context, done func(acpMessage) (bool, json.RawMessage, error)) (json.RawMessage, error) {
	timeout := time.NewTimer(acpTimeout)
	defer timeout.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			return nil, fmt.Errorf("devin acp: no answer in %s", acpTimeout)
		case m, ok := <-a.lines:
			if !ok {
				return nil, fmt.Errorf("devin acp exited: %w", ErrNoCLI)
			}
			if m.Method == "session/update" && a.onUpdate != nil {
				a.onUpdate(parseUpdate(m.Params))
			}
			if ok, res, err := done(m); ok {
				return res, err
			}
			if m.Method != "" && len(m.ID) > 0 {
				_ = a.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(m.ID), "error": map[string]any{"code": -32601, "message": "not supported by this client"}})
			}
		}
	}
}

func parseUpdate(raw json.RawMessage) acpUpdate {
	var p struct {
		SessionID string                     `json:"sessionId"`
		Meta      map[string]json.RawMessage `json:"_meta"`
		Update    struct {
			Kind    string                     `json:"sessionUpdate"`
			Meta    map[string]json.RawMessage `json:"_meta"`
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	_ = json.Unmarshal(raw, &p)
	u := acpUpdate{SessionID: p.SessionID, Kind: p.Update.Kind, Text: p.Update.Content.Text}
	str := func(key string) (s string) {
		_ = json.Unmarshal(p.Update.Meta[acpMetaPref+key], &s)
		return
	}
	u.EventID = str("eventId")
	var sender struct{ Origin, Name string }
	_ = json.Unmarshal(p.Update.Meta[acpMetaPref+"sender"], &sender)
	u.Sender = sender.Name
	var ms int64
	_ = json.Unmarshal(p.Update.Meta[acpMetaPref+"createdAtMs"], &ms)
	if ms > 0 {
		u.At = time.UnixMilli(ms)
	}
	var sess struct {
		URL string `json:"cognition.ai/url"`
	}
	_ = json.Unmarshal(p.Meta[acpMetaPref+"session"], &sess)
	u.URL = sess.URL
	return u
}

// SessionURL is the web address of a session.
func SessionURL(id string) string {
	return "https://app.devin.ai/sessions/" + strings.TrimPrefix(id, "devin-")
}

// load attaches the connection to a session; Devin replays its history as updates before it answers.
func (a *acpConn) load(ctx context.Context, id string) error {
	_, err := a.call(ctx, "session/load", map[string]any{"sessionId": id, "cwd": os.TempDir(), "mcpServers": []any{}})
	return err
}

// prompt sends a message and returns once Devin has echoed it and a moment has passed, which is when a
// session has it: the turn goes on in the cloud without this client. It does not wait for the turn.
func (a *acpConn) prompt(ctx context.Context, id, text string, grace time.Duration) error {
	if grace <= 0 {
		grace = 2 * time.Second
	}
	a.next++
	req := a.next
	if err := a.write(map[string]any{"jsonrpc": "2.0", "id": req, "method": "session/prompt",
		"params": map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": text}}}}); err != nil {
		return err
	}
	echoed := false
	var graceUp <-chan time.Time
	timeout := time.NewTimer(acpTimeout)
	defer timeout.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout.C:
			return fmt.Errorf("devin acp: the prompt was not echoed in %s", acpTimeout)
		case <-graceUp:
			return nil
		case m, ok := <-a.lines:
			if !ok {
				return fmt.Errorf("devin acp exited before it took the prompt")
			}
			switch {
			case m.Method == "session/update":
				if u := parseUpdate(m.Params); u.SessionID == id && u.Kind == "user_message_chunk" && !echoed {
					echoed, graceUp = true, time.After(grace)
				}
			case m.Method == "" && string(m.ID) == fmt.Sprint(req):
				if m.Error != nil {
					return fmt.Errorf("devin acp session/prompt: %s (%d)", m.Error.Message, m.Error.Code)
				}
				return nil // the turn already ended
			case m.Method != "" && len(m.ID) > 0:
				_ = a.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(m.ID), "error": map[string]any{"code": -32601, "message": "not supported by this client"}})
			}
		}
	}
}

// Create starts a session with a prompt. The session goes on in the cloud once Devin has the prompt.
func (c *CLI) Create(ctx context.Context, req CreateRequest) (Session, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return Session{}, fmt.Errorf("a Devin session starts with a prompt")
	}
	conn, err := c.open(ctx)
	if err != nil {
		return Session{}, err
	}
	defer conn.close()
	raw, err := conn.call(ctx, "session/new", map[string]any{"cwd": os.TempDir(), "mcpServers": []any{}})
	if err != nil {
		return Session{}, err
	}
	var res struct {
		SessionID string                     `json:"sessionId"`
		Meta      map[string]json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.SessionID == "" {
		return Session{}, fmt.Errorf("devin acp session/new: no session in the answer")
	}
	s := Session{ID: res.SessionID, URL: SessionURL(res.SessionID), Status: StatusRunning, StatusDetail: DetailWorking, Title: req.Title}
	_ = json.Unmarshal(res.Meta[acpMetaPref+"orgId"], &s.OrgID)
	if err := conn.prompt(ctx, res.SessionID, req.Prompt, c.Grace); err != nil {
		return s, fmt.Errorf("started Devin session %s (%s), but its prompt may not have gone: %w", s.ID, s.URL, err)
	}
	return s, nil
}

// acpListPages is the most pages of session/list Statuses reads.
var acpListPages = 20

// Statuses reads every session of the account with one session/list and picks out the ones asked for.
func (c *CLI) Statuses(ctx context.Context, ids []string) (map[string]Lookup, error) {
	conn, err := c.open(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.close()
	return conn.statuses(ctx, ids)
}

func (conn *acpConn) statuses(ctx context.Context, ids []string) (map[string]Lookup, error) {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	out := map[string]Lookup{}
	cursor := ""
	complete := false
	for range acpListPages {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := conn.call(ctx, "session/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Sessions []struct {
				ID        string                     `json:"sessionId"`
				Title     string                     `json:"title"`
				UpdatedAt string                     `json:"updatedAt"`
				Meta      map[string]json.RawMessage `json:"_meta"`
			} `json:"sessions"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("devin acp session/list: unexpected answer: %w", err)
		}
		for _, p := range page.Sessions {
			if !want[p.ID] {
				continue
			}
			s := Session{ID: p.ID, Title: p.Title, URL: SessionURL(p.ID)}
			get := func(key string, v any) { _ = json.Unmarshal(p.Meta[acpMetaPref+key], v) }
			var enum string
			var waiting bool
			get("sessionStatus", &s.Status)
			get("statusEnum", &enum)
			get("isArchived", &s.IsArchived)
			get("waitingForResponse", &waiting)
			get("orgId", &s.OrgID)
			s.StatusDetail = acpDetail(s.Status, enum, waiting)
			if t, err := time.Parse(time.RFC3339Nano, p.UpdatedAt); err == nil {
				s.UpdatedAt = t.UnixMilli()
			}
			var created string
			get("createdAt", &created)
			if t, err := time.Parse(time.RFC3339Nano, created); err == nil {
				s.CreatedAt = t.UnixMilli()
			}
			out[p.ID] = Lookup{Session: s}
		}
		if page.NextCursor == "" || len(out) == len(want) {
			complete = true
			break
		}
		cursor = page.NextCursor
	}
	if !complete {
		// The list goes on past what was read: a session not found yet is not known to be gone.
		for id := range want {
			if _, ok := out[id]; !ok {
				out[id] = Lookup{Session: Session{ID: id, URL: SessionURL(id)}, Err: fmt.Errorf("devin session %s is not in the first %d pages of the session list", id, acpListPages)}
			}
		}
	}
	return out, nil
}

// acpDetail maps what the cloud's session list says (its statusEnum) to a REST status_detail. "blocked" is
// what a session that finished a turn and waits for its user shows; the enum's other values are not
// documented, so any other than "working" is taken as waiting.
func acpDetail(status, enum string, waiting bool) string {
	switch {
	case status != StatusRunning && status != StatusClaimed && status != StatusNew:
		return ""
	case enum == "working" && !waiting:
		return DetailWorking
	case enum == "":
		return DetailWorking
	}
	return DetailWaitingForUser
}

// Messages reads a session's messages: Devin replays them when a client loads the session.
func (c *CLI) Messages(ctx context.Context, id string) ([]Message, error) {
	conn, err := c.open(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.close()
	var msgs []Message
	conn.onUpdate = func(u acpUpdate) {
		if u.SessionID != id || (u.Kind != "user_message_chunk" && u.Kind != "agent_message_chunk") || strings.TrimSpace(u.Text) == "" {
			return
		}
		m := Message{EventID: u.EventID, Source: "devin", Text: u.Text, Username: u.Sender}
		if u.Kind == "user_message_chunk" {
			m.Source = "user"
		}
		if !u.At.IsZero() {
			m.CreatedAt = u.At.UnixMilli()
		}
		msgs = append(msgs, m)
	}
	if err := conn.load(ctx, id); err != nil {
		return nil, err
	}
	return msgs, nil
}

// Send gives a session a message, which Devin runs when its turn comes.
func (c *CLI) Send(ctx context.Context, id, text string) error {
	conn, err := c.open(ctx)
	if err != nil {
		return err
	}
	defer conn.close()
	if err := conn.load(ctx, id); err != nil {
		return err
	}
	return conn.prompt(ctx, id, text, c.Grace)
}

// Stop cancels the turn the session is in the middle of. The ACP relay has no way to end a session, which
// stays on Devin until it is archived there or sleeps from inactivity.
func (c *CLI) Stop(ctx context.Context, id string) (string, error) {
	conn, err := c.open(ctx)
	if err != nil {
		return "", err
	}
	defer conn.close()
	if err := conn.load(ctx, id); err != nil {
		return "", err
	}
	// An idle snapshot can predate the prompt. Only accept a new idle revision,
	// observed twice, or a terminal state. Otherwise keep the local handle.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	read := func() (Session, error) {
		found, err := conn.statuses(ctx, []string{id})
		if err != nil {
			return Session{}, err
		}
		l, ok := found[id]
		if !ok {
			return Session{}, fmt.Errorf("cannot confirm cancellation: Devin session %s not listed", id)
		}
		return l.Session, l.Err
	}
	// A loaded session may not be listed yet. The baseline is only for
	// confirmation; its absence must never prevent the cancellation request.
	before, baselineErr := read()
	if err := conn.write(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": id}}); err != nil {
		return "", err
	}
	var idleRevision int64
	for {
		now, err := read()
		if err != nil {
			return "", err
		}
		if now.Ended() {
			break
		}
		if baselineErr != nil {
			return "", fmt.Errorf("sent cancellation but cannot verify the prior state: %w", baselineErr)
		}
		if now.StatusDetail == DetailWaitingForUser && before.UpdatedAt > 0 && now.UpdatedAt > before.UpdatedAt {
			if idleRevision == now.UpdatedAt {
				break
			}
			idleRevision = now.UpdatedAt
		} else {
			idleRevision = 0
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("cannot confirm cancellation of %s: %w", id, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
	return "cancelled its turn and stopped following Devin session " + id + "; it stays on Devin until archived (" + SessionURL(id) + ")", nil
}
