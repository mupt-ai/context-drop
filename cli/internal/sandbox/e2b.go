// Package sandbox gives an agent a computer: an E2B sandbox that the server
// creates on first use, lets pause when idle, and resumes on the next call.
//
// It talks to two HTTP APIs with the standard library only:
//
//   - the control plane (https://api.e2b.app, header X-API-Key) to create,
//     connect (resume), pause and kill sandboxes;
//   - envd, the daemon inside each sandbox, at https://49983-<id>.<domain>,
//     authorized by the sandbox's envdAccessToken in X-Access-Token. Commands
//     go through its Connect RPC service process.Process (JSON codec), files
//     through its plain HTTP /files endpoint.
//
// The API key never leaves the server; only the server calls envd.
package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// envdPort is the port envd listens on inside every sandbox.
const envdPort = 49983

// user is the sandbox account commands run as and files belong to.
const user = "user"

// homeDir is that account's home, the default working directory.
const homeDir = "/home/user"

// ErrGone means the sandbox no longer exists (it was killed or its paused
// snapshot expired), so the caller should create a new one.
var ErrGone = errors.New("e2b: sandbox no longer exists")

// ErrNotRunning means envd could not be reached because the sandbox is not
// running (E2B's proxy answers 502 for a paused sandbox). Connect resumes it.
var ErrNotRunning = errors.New("e2b: sandbox is not running")

// ErrTooLarge is returned by ReadFile, along with the first max bytes, when
// the file is longer than max.
var ErrTooLarge = errors.New("e2b: file is larger than the read limit")

// E2B is a client for E2B sandboxes. The zero value is usable once Key is set.
type E2B struct {
	Key      string
	API      string       // control plane; default "https://api.e2b.app"
	Domain   string       // sandbox domain when the API returns none; default "e2b.app"
	Template string       // default "base"
	HTTP     *http.Client // default: no overall timeout (commands stream), bounded dial/TLS/header waits

	envdURL string // tests: envd base URL for every sandbox
}

// Box is a running sandbox, as Create or Connect returns it.
type Box struct {
	ID     string
	Domain string
	Token  string // envdAccessToken, sent to envd as X-Access-Token
}

// Result is what a command produced.
type Result struct {
	Stdout, Stderr string
	ExitCode       int
	Truncated      bool // a stream was longer than maxOut and lost its start
}

var defaultHTTP = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ForceAttemptHTTP2:     true,
	TLSHandshakeTimeout:   15 * time.Second,
	ResponseHeaderTimeout: 3 * time.Minute, // create and resume can take a while
	IdleConnTimeout:       90 * time.Second,
	MaxIdleConnsPerHost:   16,
}}

func (e *E2B) client() *http.Client {
	if e.HTTP != nil {
		return e.HTTP
	}
	return defaultHTTP
}

func (e *E2B) api() string {
	if e.API != "" {
		return strings.TrimRight(e.API, "/")
	}
	return "https://api.e2b.app"
}

func (e *E2B) domain() string {
	if e.Domain != "" {
		return e.Domain
	}
	return "e2b.app"
}

func (e *E2B) template() string {
	if e.Template != "" {
		return e.Template
	}
	return "base"
}

// seconds turns an idle window into the API's timeout: whole seconds, at least 1.
func seconds(idle time.Duration) int {
	if idle <= 0 {
		return 300
	}
	s := int((idle + time.Second - 1) / time.Second)
	return max(s, 1)
}

// sandboxResp is the part of the API's Sandbox object this client uses.
type sandboxResp struct {
	SandboxID       string  `json:"sandboxID"`
	EnvdAccessToken string  `json:"envdAccessToken"`
	Domain          *string `json:"domain"`
}

func (e *E2B) box(r sandboxResp) Box {
	b := Box{ID: r.SandboxID, Token: r.EnvdAccessToken, Domain: e.domain()}
	if r.Domain != nil && *r.Domain != "" {
		b.Domain = *r.Domain
	}
	return b
}

// Create starts a sandbox that pauses (keeping its filesystem and memory)
// after idle without a Connect, instead of being killed.
func (e *E2B) Create(ctx context.Context, idle time.Duration, metadata map[string]string) (Box, error) {
	body := map[string]any{
		"templateID": e.template(),
		"timeout":    seconds(idle),
		"autoPause":  true,
	}
	if len(metadata) > 0 {
		body["metadata"] = metadata
	}
	var r sandboxResp
	if _, err := e.call(ctx, http.MethodPost, "/v2/sandboxes", body, &r); err != nil {
		return Box{}, err
	}
	if r.SandboxID == "" {
		return Box{}, errors.New("e2b: create returned no sandboxID")
	}
	return e.box(r), nil
}

// Connect returns a running sandbox, resuming it if it is paused, and pushes
// its idle deadline out to at least idle from now (it never shortens it).
// A sandbox that no longer exists gives ErrGone.
func (e *E2B) Connect(ctx context.Context, id string, idle time.Duration) (Box, error) {
	var r sandboxResp
	status, err := e.call(ctx, http.MethodPost, "/v2/sandboxes/"+url.PathEscape(id)+"/connect",
		map[string]any{"timeout": seconds(idle)}, &r)
	if status == http.StatusNotFound {
		return Box{}, ErrGone
	}
	if err != nil {
		return Box{}, err
	}
	if r.SandboxID == "" {
		r.SandboxID = id
	}
	return e.box(r), nil
}

// Pause snapshots a running sandbox now. Pausing one that is already paused
// is not an error; one that no longer exists gives ErrGone.
func (e *E2B) Pause(ctx context.Context, id string) error {
	status, err := e.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/pause", nil, nil)
	switch status {
	case http.StatusNotFound:
		return ErrGone
	case http.StatusConflict: // already paused
		return nil
	}
	return err
}

// Kill deletes a sandbox and its snapshot. A sandbox that is already gone is
// not an error.
func (e *E2B) Kill(ctx context.Context, id string) error {
	status, err := e.call(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), nil, nil)
	if status == http.StatusNotFound {
		return nil
	}
	return err
}

// call sends a control-plane request and decodes a 2xx JSON answer into out.
// It returns the HTTP status (0 if none arrived) so callers can map 404 and 409.
func (e *E2B) call(ctx context.Context, method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		buf, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.api()+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-API-Key", e.Key)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.client().Do(req)
	if err != nil {
		return 0, fmt.Errorf("e2b: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("e2b: %s %s: %s", method, path, httpError(resp))
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("e2b: %s %s: decode: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// httpError describes a failed response from either API, which both answer
// with {"code": ..., "message": ...}.
func httpError(resp *http.Response) string {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Message string `json:"message"`
	}
	msg := strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &e) == nil && e.Message != "" {
		msg = e.Message
	}
	if msg == "" {
		return resp.Status
	}
	return resp.Status + ": " + msg
}

// envd builds a request to the sandbox's daemon. Every envd request carries
// the access token, the routing headers the SDKs send, and selects the
// account by HTTP Basic auth with an empty password (how envd picks the user
// for RPCs; /files takes a username query parameter instead).
func (e *E2B) envd(ctx context.Context, b Box, method, path string, body io.Reader) (*http.Request, error) {
	base := e.envdURL
	if base == "" {
		base = fmt.Sprintf("https://%d-%s.%s", envdPort, b.ID, b.Domain)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, body)
	if err != nil {
		return nil, err
	}
	if b.Token != "" {
		req.Header.Set("X-Access-Token", b.Token)
	}
	req.Header.Set("E2b-Sandbox-Id", b.ID)
	req.Header.Set("E2b-Sandbox-Port", strconv.Itoa(envdPort))
	req.SetBasicAuth(user, "")
	return req, nil
}

// envdError describes a failed envd response, as ErrNotRunning when the
// proxy says the sandbox is not there (it is paused, or gone).
func envdError(op string, resp *http.Response) error {
	if resp.StatusCode == http.StatusBadGateway {
		return fmt.Errorf("%s: %w (%s)", op, ErrNotRunning, httpError(resp))
	}
	return fmt.Errorf("%s: %s", op, httpError(resp))
}

// Wire types for process.Process, in protobuf's JSON mapping.
type (
	processConfig struct {
		Cmd  string            `json:"cmd"`
		Args []string          `json:"args"`
		Envs map[string]string `json:"envs,omitempty"`
		Cwd  string            `json:"cwd,omitempty"`
	}
	startRequest struct {
		Process processConfig `json:"process"`
		Stdin   bool          `json:"stdin"`
	}
	processEvent struct {
		Event struct {
			Start *struct {
				Pid uint32 `json:"pid"`
			} `json:"start"`
			Data *struct {
				Stdout []byte `json:"stdout"` // base64 in JSON; encoding/json decodes it
				Stderr []byte `json:"stderr"`
			} `json:"data"`
			End *struct {
				ExitCode int `json:"exitCode"`
			} `json:"end"`
		} `json:"event"`
	}
	endStream struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
)

// Connect envelope flags.
const (
	flagCompressed = 0x01
	flagEndStream  = 0x02
)

// maxFrame bounds one streamed message so a broken stream cannot make Run
// allocate without limit. envd sends output in small chunks.
const maxFrame = 16 << 20

// Run runs `bash -l -c command` as "user" in cwd (default /home/user) with env
// added to the sandbox environment. Each of stdout and stderr keeps its last
// maxOut bytes (maxOut <= 0 keeps everything); Truncated says if any was cut.
//
// A command that exits non-zero is not an error: see Result.ExitCode, which is
// -1 when a signal killed the process. Run stops at ctx's deadline, kills the
// process (best effort) and returns what it gathered with an error saying it
// timed out. A paused sandbox gives ErrNotRunning; Connect first.
func (e *E2B) Run(ctx context.Context, b Box, command, cwd string, env map[string]string, maxOut int) (Result, error) {
	if cwd == "" {
		cwd = homeDir
	}
	msg, err := json.Marshal(startRequest{
		Process: processConfig{Cmd: "/bin/bash", Args: []string{"-l", "-c", command}, Envs: env, Cwd: cwd},
	})
	if err != nil {
		return Result{}, err
	}
	frame := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(msg)))
	frame = append(frame, msg...)

	req, err := e.envd(ctx, b, http.MethodPost, "/process.Process/Start", bytes.NewReader(frame))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/connect+json")
	req.Header.Set("Connect-Protocol-Version", "1")
	// Ask envd for keepalive events so a quiet command's stream is not cut
	// by an idle proxy.
	req.Header.Set("Keepalive-Ping-Interval", "50")

	var stdout, stderr tail
	stdout.max, stderr.max = maxOut, maxOut
	var pid uint32
	result := func() Result {
		return Result{
			Stdout: stdout.String(), Stderr: stderr.String(),
			ExitCode: -1, Truncated: stdout.cut || stderr.cut,
		}
	}
	timedOut := func(cause error) (Result, error) {
		if pid != 0 {
			e.kill(b, pid)
		}
		if errors.Is(cause, context.DeadlineExceeded) {
			return result(), fmt.Errorf("e2b: command timed out: %w", cause)
		}
		return result(), fmt.Errorf("e2b: command stopped: %w", cause)
	}

	resp, err := e.client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return timedOut(ctx.Err())
		}
		return Result{}, fmt.Errorf("e2b: run: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Result{}, envdError("e2b: run", resp)
	}

	r := bufio.NewReader(resp.Body)
	var head [5]byte
	for {
		if _, err := io.ReadFull(r, head[:]); err != nil {
			if ctx.Err() != nil {
				return timedOut(ctx.Err())
			}
			if err == io.EOF {
				return result(), errors.New("e2b: run: stream ended before the command exited")
			}
			return result(), fmt.Errorf("e2b: run: %w", err)
		}
		flags, n := head[0], binary.BigEndian.Uint32(head[1:])
		if n > maxFrame {
			return result(), fmt.Errorf("e2b: run: %d-byte message exceeds limit", n)
		}
		if flags&flagCompressed != 0 {
			return result(), errors.New("e2b: run: compressed message (none was negotiated)")
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			if ctx.Err() != nil {
				return timedOut(ctx.Err())
			}
			return result(), fmt.Errorf("e2b: run: %w", err)
		}

		if flags&flagEndStream != 0 {
			var end endStream
			if err := json.Unmarshal(buf, &end); err != nil {
				return result(), fmt.Errorf("e2b: run: bad end of stream: %w", err)
			}
			if end.Error != nil {
				return result(), fmt.Errorf("e2b: run: %s: %s", end.Error.Code, end.Error.Message)
			}
			return result(), errors.New("e2b: run: stream ended before the command exited")
		}

		var ev processEvent
		if err := json.Unmarshal(buf, &ev); err != nil {
			return result(), fmt.Errorf("e2b: run: bad event: %w", err)
		}
		switch {
		case ev.Event.Start != nil:
			pid = ev.Event.Start.Pid
		case ev.Event.Data != nil:
			stdout.Write(ev.Event.Data.Stdout)
			stderr.Write(ev.Event.Data.Stderr)
		case ev.Event.End != nil:
			// envd omits exitCode when it is 0, reports -1 for a process a
			// signal killed, and fills "error" with the status even for a
			// plain non-zero exit, so the exit code alone tells the outcome.
			res := result()
			res.ExitCode = ev.Event.End.ExitCode
			return res, nil
		}
	}
}

// kill sends SIGKILL to a process, best effort, on its own short deadline
// since the caller's has usually passed.
func (e *E2B) kill(b Box, pid uint32) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]any{
		"process": map[string]any{"pid": pid},
		"signal":  "SIGNAL_SIGKILL",
	})
	req, err := e.envd(ctx, b, http.MethodPost, "/process.Process/SendSignal", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	if resp, err := e.client().Do(req); err == nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

// tail keeps the last max bytes written to it.
type tail struct {
	max int
	buf []byte
	cut bool
}

func (t *tail) Write(p []byte) {
	t.buf = append(t.buf, p...)
	// Trim lazily so a chatty command costs amortized O(1) per byte.
	if t.max > 0 && len(t.buf) > 2*t.max {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
		t.cut = true
	}
}

func (t *tail) String() string {
	b := t.buf
	if t.max > 0 && len(b) > t.max {
		b = b[len(b)-t.max:]
		t.cut = true
	}
	if t.cut {
		// Don't start on half a character.
		for i := 0; i < utf8.UTFMax-1 && len(b) > 0 && !utf8.RuneStart(b[0]); i++ {
			b = b[1:]
		}
	}
	return string(b)
}

// ReadFile returns a file's contents. Relative paths resolve against
// /home/user. A file longer than max (max > 0) gives its first max bytes and
// ErrTooLarge; a missing file gives an error wrapping fs.ErrNotExist.
func (e *E2B) ReadFile(ctx context.Context, b Box, path string, max int) ([]byte, error) {
	req, err := e.envd(ctx, b, http.MethodGet, "/files?"+fileQuery(path), nil)
	if err != nil {
		return nil, err
	}
	resp, err := e.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("e2b: read %s: %w", path, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("e2b: read %s: %w", path, fs.ErrNotExist)
	case resp.StatusCode != http.StatusOK:
		return nil, envdError("e2b: read "+path, resp)
	}
	var body io.Reader = resp.Body
	if max > 0 {
		body = io.LimitReader(resp.Body, int64(max)+1)
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, fmt.Errorf("e2b: read %s: %w", path, err)
	}
	if max > 0 && len(data) > max {
		return data[:max], ErrTooLarge
	}
	return data, nil
}

// WriteFile writes data to path as "user", replacing any file there; envd
// creates missing parent directories. Relative paths resolve against /home/user.
func (e *E2B) WriteFile(ctx context.Context, b Box, path string, data []byte) error {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", path)
	if err != nil {
		return err
	}
	part.Write(data)
	if err := mw.Close(); err != nil {
		return err
	}
	req, err := e.envd(ctx, b, http.MethodPost, "/files?"+fileQuery(path), &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := e.client().Do(req)
	if err != nil {
		return fmt.Errorf("e2b: write %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return envdError("e2b: write "+path, resp)
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

func fileQuery(path string) string {
	return url.Values{"path": {path}, "username": {user}}.Encode()
}
