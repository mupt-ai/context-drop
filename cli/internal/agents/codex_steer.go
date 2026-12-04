package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// codexRPC talks JSON-RPC to a Codex app-server over a Dialog.
type codexRPC struct {
	server Dialog
	next   int
}

// codexRPCError is an error the app-server answered with. The request was
// refused, so it changed nothing.
type codexRPCError struct{ method, message string }

func (e *codexRPCError) Error() string {
	return fmt.Sprintf("codex app-server %s: %s", e.method, e.message)
}

// codexWriteError is a request that never left: nothing reached the app-server, so nothing changed.
type codexWriteError struct{ err error }

func (e *codexWriteError) Error() string { return e.err.Error() }
func (e *codexWriteError) Unwrap() error { return e.err }

// call sends a request and returns its result, passing over the notifications in between.
func (c *codexRPC) call(method string, params any) (map[string]any, error) {
	c.next++
	req, err := json.Marshal(map[string]any{"id": c.next, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if err := c.server.Send(req); err != nil {
		return nil, &codexWriteError{fmt.Errorf("codex app-server %s: %w", method, err)}
	}
	for {
		line, err := c.server.Recv()
		if err != nil {
			return nil, fmt.Errorf("codex app-server %s: no answer: %w", method, err)
		}
		var msg map[string]any
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		if id, ok := msg["id"].(float64); !ok || int(id) != c.next || msg["method"] != nil {
			continue
		}
		if e := obj(msg, "error"); e != nil {
			return nil, &codexRPCError{method, oneLine(str(e, "message"), 200)}
		}
		return obj(msg, "result"), nil
	}
}

func (c *codexRPC) initialize() error {
	if _, err := c.call("initialize", map[string]any{"clientInfo": map[string]any{"name": "context-drop", "title": "Context Drop", "version": "1"}}); err != nil {
		return err
	}
	return c.server.Send([]byte(`{"method":"initialized"}`))
}

// codexSteer hands text to the turn a Codex thread is running, which takes it
// in at its next tool boundary, as a message to a busy Claude Code session
// is. It reports false, having delivered nothing, when the thread has no
// turn running or the server cannot steer it (an older codex, a review or
// compaction turn, a turn that just ended); the caller then queues it. An
// error means the steer was written but its answer was lost, so the message may
// have landed and must not be queued as well.
func codexSteer(ctx context.Context, env *Env, bin, remote, token, thread, text string) (bool, error) {
	if env.CodexServer == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	server, err := env.CodexServer(ctx, bin, remote, token)
	if err != nil {
		return false, nil
	}
	defer server.Close()
	rpc := &codexRPC{server: server}
	if rpc.initialize() != nil {
		return false, nil
	}
	// Twice, for a turn that ends and another that starts between reading it and steering it.
	for range 2 {
		turns, err := rpc.call("thread/turns/list", map[string]any{"threadId": thread, "limit": 1, "itemsView": "notLoaded"})
		if err != nil {
			return false, nil
		}
		list, _ := turns["data"].([]any)
		if len(list) == 0 {
			return false, nil
		}
		turn, _ := list[0].(map[string]any)
		if str(turn, "status") != "inProgress" || str(turn, "id") == "" {
			return false, nil
		}
		_, err = rpc.call("turn/steer", map[string]any{
			"threadId":       thread,
			"expectedTurnId": str(turn, "id"),
			"input":          []any{map[string]any{"type": "text", "text": text, "text_elements": []any{}}},
		})
		var refused *codexRPCError
		var unsent *codexWriteError
		switch {
		case err == nil:
			return true, nil
		case errors.As(err, &unsent):
			// The request never left, so nothing landed and the queue can still take the message.
			return false, nil
		case !errors.As(err, &refused):
			return false, fmt.Errorf("steered the running Codex turn but heard nothing back, so it was not queued as well (it may have landed): %w", err)
		case !strings.Contains(refused.message, "expected active turn id"):
			return false, nil
		}
	}
	return false, nil
}

// dialCodexServer connects to a Codex app-server's websocket: remote's
// ws:// or wss:// address with a bearer token, or, for unix:// or none, the
// control socket that `codex app-server proxy` reaches (the shared daemon's
// by default).
func dialCodexServer(ctx context.Context, bin, remote, token string) (Dialog, error) {
	opts := &websocket.DialOptions{}
	url := remote
	var proxy *exec.Cmd
	if !strings.HasPrefix(remote, "ws://") && !strings.HasPrefix(remote, "wss://") {
		args := []string{"app-server", "proxy"}
		if path := strings.TrimPrefix(remote, "unix://"); path != "" {
			args = append(args, "--sock", path)
		}
		proxy = exec.CommandContext(ctx, bin, args...)
		stdin, err := proxy.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := proxy.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := proxy.Start(); err != nil {
			return nil, err
		}
		conn := &pipeConn{Reader: stdout, WriteCloser: stdin}
		opts.HTTPClient = &http.Client{Transport: &http.Transport{
			DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil },
		}}
		url = "ws://localhost/"
	} else if token != "" {
		opts.HTTPHeader = http.Header{"Authorization": {"Bearer " + token}}
	}
	conn, _, err := websocket.Dial(ctx, url, opts)
	if err != nil {
		if proxy != nil {
			_ = proxy.Process.Kill()
			_ = proxy.Wait()
		}
		return nil, err
	}
	conn.SetReadLimit(64 << 20)
	return &wsDialog{ctx: ctx, conn: conn, proxy: proxy}, nil
}

type wsDialog struct {
	ctx   context.Context
	conn  *websocket.Conn
	proxy *exec.Cmd
}

func (d *wsDialog) Send(line []byte) error {
	return d.conn.Write(d.ctx, websocket.MessageText, line)
}

func (d *wsDialog) Recv() ([]byte, error) {
	_, b, err := d.conn.Read(d.ctx)
	return b, err
}

func (d *wsDialog) Close() error {
	_ = d.conn.CloseNow()
	if d.proxy != nil {
		_ = d.proxy.Process.Kill()
		_ = d.proxy.Wait()
	}
	return nil
}

// pipeConn is a command's standard input and output as a net.Conn.
type pipeConn struct {
	io.Reader
	io.WriteCloser
}

func (pipeConn) LocalAddr() net.Addr              { return pipeAddr{} }
func (pipeConn) RemoteAddr() net.Addr             { return pipeAddr{} }
func (pipeConn) SetDeadline(time.Time) error      { return nil }
func (pipeConn) SetReadDeadline(time.Time) error  { return nil }
func (pipeConn) SetWriteDeadline(time.Time) error { return nil }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "codex app-server proxy" }
