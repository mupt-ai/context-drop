package orgtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/api/orgserver/orgtest/workertransport"
	"contextdrop.dev/context-drop/internal/hires"
)

const WorkerSecret = "worker-secret"

// FakeWorker is a deterministic stand-in for the hires worker used in hire tests.
type FakeWorker struct {
	*httptest.Server
	// PostTool and ReadTool name the messaging extension tools invoked by test commands
	// ("post in TO: TEXT", "read CHANNEL", and replies to "channel: ID").
	PostTool string
	ReadTool string

	Stall    bool
	Stalled  chan struct{}
	Resume   chan struct{}
	once     sync.Once
	Down     atomic.Int32
	Mu       sync.Mutex
	Killed   []string
	Turns    []WorkerTurn
	Reads    atomic.Int32
	held     chan struct{}
	turnGate chan struct{}
}

func (f *FakeWorker) Hold() (release func()) {
	gate := make(chan struct{})
	f.Mu.Lock()
	f.held = gate
	f.Mu.Unlock()
	return func() {
		f.Mu.Lock()
		f.held = nil
		f.Mu.Unlock()
		close(gate)
	}
}

// HoldTurns holds the stand-in after receiving a run and before it responds.
func (f *FakeWorker) HoldTurns() func() {
	gate := make(chan struct{})
	f.Mu.Lock()
	f.turnGate = gate
	f.Mu.Unlock()
	return sync.OnceFunc(func() {
		f.Mu.Lock()
		f.turnGate = nil
		f.Mu.Unlock()
		close(gate)
	})
}

type WorkerTurn struct {
	Agent, Text, Key, ID, Scope string
	Model                       WorkerModel
	Images                      []WorkerImage
	Token                       string
}

type WorkerImage struct {
	Data     string
	MimeType string `json:"mime_type"`
	Name     string
}

type WorkerModel struct {
	Provider, Model string
	BaseURL         string `json:"base_url"`
}

func (f *FakeWorker) Given() []WorkerTurn {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return slices.Clone(f.Turns)
}

type computer struct{ Key, Template string }

var (
	channelRE = regexp.MustCompile(`(?m)^channel: (\S+)$`)
	threadRE  = regexp.MustCompile(`(?m)^thread: (\S+)$`)
	fromAgent = regexp.MustCompile(`From agent (\S+)\.`)
	postInRE  = regexp.MustCompile(`^post in (\S+): (.*)$`)
	readRE    = regexp.MustCompile(`^read (\S+)$`)
	startRE   = regexp.MustCompile(`^start (\S+) on (\S+?)(?: in (\S+))?(?: as ([^:]+))?: (.*)$`)
	listRE    = regexp.MustCompile(`^sessions on (\S+)$`)
	fromApp   = regexp.MustCompile(`From the app "[^"]*" over the API`)
	tellRE    = regexp.MustCompile(`^tell (\S+): (.*)$`)
)

type workerEntry struct {
	Role   string        `json:"role"`
	Job    string        `json:"job,omitempty"`
	Text   string        `json:"text,omitempty"`
	Name   string        `json:"name,omitempty"`
	Input  string        `json:"input,omitempty"`
	Result string        `json:"result,omitempty"`
	Failed bool          `json:"failed,omitempty"`
	Images []WorkerImage `json:"images,omitempty"`
}

var fakeWorkers sync.Map

// NewFakeWorker creates a standalone FakeWorker HTTP server.
func NewFakeWorker(t *testing.T, postTool, readTool string) *FakeWorker {
	t.Helper()
	w := &FakeWorker{PostTool: postTool, ReadTool: readTool}
	w.Server = httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(w.Close)
	return w
}

// NewAgents creates a hires.Ext backed by a FakeWorker.
func NewAgents(t *testing.T, postTool, readTool string) *hires.Ext {
	t.Helper()
	w := NewFakeWorker(t, postTool, readTool)
	fakeWorkers.Store(w.URL, w)
	return &hires.Ext{
		Every:       20 * time.Millisecond,
		Retry:       20 * time.Millisecond,
		Worker:      w.URL,
		WorkerToken: WorkerSecret,
		E2BKey:      "e2b-server-key",
	}
}

func FakeWorkerOf(t *testing.T, ext *hires.Ext) *FakeWorker {
	t.Helper()
	w, ok := fakeWorkers.Load(ext.Worker)
	if !ok {
		t.Fatalf("no stand-in worker at %s", ext.Worker)
	}
	return w.(*FakeWorker)
}

type logAt struct {
	api, org, token, turn, scope, reader, readerSince, readerSource string
	last                                                            int64
	entries                                                         []workerEntry
}

func (l *logAt) call(path string, in, out any) (int, error) {
	raw, _ := json.Marshal(in)
	req, _ := http.NewRequest(http.MethodPost, l.api+"/v1/"+l.org+"/agents/"+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+l.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode == http.StatusOK && out != nil {
		return res.StatusCode, json.Unmarshal(body, out)
	}
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, fmt.Errorf("%s: %s", res.Status, body)
	}
	return res.StatusCode, nil
}

func (l *logAt) load() error {
	var opened struct {
		Entries []struct {
			Seq  int64  `json:"seq"`
			Data string `json:"data"`
		} `json:"entries"`
	}
	if _, err := l.call("log/open", map[string]any{"seq": 0, "id": "", "turn": l.turn, "scope": l.scope, "reader": l.reader, "reader_since": l.readerSince, "reader_source": l.readerSource}, &opened); err != nil {
		return err
	}
	l.last, l.entries = 0, nil
	for _, e := range opened.Entries {
		var en workerEntry
		if json.Unmarshal([]byte(e.Data), &en) == nil {
			l.entries = append(l.entries, en)
		}
		l.last = e.Seq
	}
	return nil
}

func (l *logAt) add(en workerEntry) (int, error) {
	data, _ := json.Marshal(en)
	code, err := l.call("log/commit", map[string]any{"turn": l.turn, "scope": l.scope, "seq": l.last + 1, "id": fmt.Sprintf("e%d", l.last+1), "data": string(data)}, nil)
	if err == nil {
		l.last++
		l.entries = append(l.entries, en)
	}
	return code, err
}

func (f *FakeWorker) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/agent" {
		workertransport.WorkerSession(w, r, WorkerSecret, f.runInput)
		return
	}
	send := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	if r.Header.Get("X-Agents-Token") != WorkerSecret {
		send(http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var in workerInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		send(http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	log := &logAt{turn: in.ID, scope: in.Scope, api: in.API, org: in.Org, token: in.Token}
	switch r.URL.Path {
	case "/v1/check":
		if strings.Contains(in.Key, "wrong") {
			send(http.StatusOK, map[string]string{"failed": "401: invalid x-api-key"})
			return
		}
		send(http.StatusOK, map[string]string{"failed": ""})
	case "/v1/forget":
		send(http.StatusOK, struct{}{})
	case "/v1/computer/check":
		failed := ""
		if in.Key == "e2b-wrong" {
			failed = "401: Invalid API key"
		}
		send(http.StatusOK, map[string]string{"failed": failed})
	case "/v1/computer/kill":
		f.Mu.Lock()
		f.Killed = append(f.Killed, in.Agent+" in "+in.Key)
		f.Mu.Unlock()
		send(http.StatusOK, struct{}{})
	case "/v1/read":
		log.reader, log.readerSince, log.readerSource = in.Reader, in.ReaderSince, in.ReaderSource
		f.Reads.Add(1)
		f.Mu.Lock()
		gate := f.held
		f.Mu.Unlock()
		if gate != nil {
			<-gate
		}
		if err := log.load(); err != nil {
			send(http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		var out []workerEntry
		for _, e := range log.entries {
			if e.Role == "user" || e.Role == "assistant" || e.Role == "tool" {
				out = append(out, e)
			}
		}
		send(http.StatusOK, map[string]any{"entries": out})

	default:
		send(http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

type workerInput struct {
	Org, Agent, ID, Text, API, Token, Key, System, Scope string
	Reader                                               string `json:"reader"`
	ReaderSince                                          string `json:"reader_since"`
	ReaderSource                                         string `json:"reader_source"`
	Model                                                WorkerModel
	Tools                                                []struct{ Name string }
	Computer                                             *computer
	Images                                               []WorkerImage
}

func (f *FakeWorker) runInput(ctx context.Context, in workerInput, _ <-chan workertransport.Offer) (int, any) {
	log := &logAt{turn: in.ID, scope: in.Scope, api: in.API, org: in.Org, token: in.Token}

	if f.Down.Add(-1) >= 0 {
		return http.StatusServiceUnavailable, map[string]string{"error": "the worker is starting"}
	}
	f.Mu.Lock()
	f.Turns = append(f.Turns, WorkerTurn{Agent: in.Agent, ID: in.ID, Scope: in.Scope, Text: in.Text, Key: in.Key, Model: in.Model, Images: in.Images, Token: in.Token})
	gate := f.turnGate
	f.Mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return 500, nil
		}
	}
	failed, code, err := f.turn(ctx, log, in.ID, in.Text, in.Tools, in.Computer, in.Images)
	switch {
	case code == http.StatusConflict:
		return http.StatusConflict, map[string]any{"error": "another server is writing this hire's conversation", "written": true}
	case err != nil:
		return http.StatusInternalServerError, map[string]string{"error": err.Error()}
	default:
		return http.StatusOK, map[string]string{"failed": failed}
	}
}

func (f *FakeWorker) turn(ctx context.Context, log *logAt, id, text string, tools []struct{ Name string }, box *computer, images []WorkerImage) (failed string, code int, err error) {
	if err := log.load(); err != nil {
		return "", 0, err
	}
	at := slices.IndexFunc(log.entries, func(e workerEntry) bool { return e.Role == "user" && e.Job == id })
	if at < 0 {
		if code, err := log.add(workerEntry{Role: "user", Job: id, Text: text, Images: images}); err != nil {
			return "", code, err
		}
		at = len(log.entries) - 1
	}
	if slices.ContainsFunc(log.entries[at+1:], func(e workerEntry) bool { return e.Role == "assistant" }) {
		return "", 0, nil
	}
	said := text[strings.LastIndex(text, "\n")+1:]
	given := map[string]bool{}
	for _, t := range tools {
		given[t.Name] = true
	}
	done := func(e workerEntry) (string, int, error) {
		code, err := log.add(e)
		return "", code, err
	}
	if said == "break" {
		return "400: the model refused", 0, nil
	}
	if said == "stall once" && f.Stall {
		stalled := false
		f.once.Do(func() { stalled = true })
		if stalled {
			close(f.Stalled)
			select {
			case <-f.Resume:
			case <-ctx.Done():
				return "", 0, ctx.Err()
			}
		}
	}
	said, force := strings.CutPrefix(said, "force ")
	postTool := f.PostTool
	if postTool == "" {
		postTool = "message_ext"
	}
	readTool := f.ReadTool
	if readTool == "" {
		readTool = "read_ext"
	}
	name, args := "", map[string]any{}
	switch m := postInRE.FindStringSubmatch(said); {
	case strings.HasPrefix(said, "app: "):
		name, args = "message_app", map[string]any{"text": strings.TrimPrefix(said, "app: ")}
	case strings.HasPrefix(said, "run: "):
		name, args = "bash", map[string]any{"command": strings.TrimPrefix(said, "run: ")}
	case m != nil:
		name, args = postTool, map[string]any{"to": m[1], "text": m[2]}
	case readRE.MatchString(said):
		name, args = readTool, map[string]any{"channel": readRE.FindStringSubmatch(said)[1]}
	case startRE.MatchString(said):
		m := startRE.FindStringSubmatch(said)
		name, args = "start_agent", map[string]any{"harness": m[1], "machine": m[2], "prompt": m[5]}
		if m[3] != "" {
			args["session"] = m[3]
		}
		if m[4] != "" {
			args["name"] = m[4]
		}
	case strings.HasPrefix(said, "call "):
		var raw string
		name, raw, _ = strings.Cut(strings.TrimPrefix(said, "call "), " ")
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return done(workerEntry{Role: "assistant", Text: "bad call: " + err.Error()})
		}
	case listRE.MatchString(said):
		name, args = "list_sessions", map[string]any{"machine": listRE.FindStringSubmatch(said)[1]}
	case said == "list agents":
		name = "list_agents"
	case tellRE.MatchString(said):
		m := tellRE.FindStringSubmatch(said)
		name, args = "message_agent", map[string]any{"id": m[1], "text": m[2]}
	case channelRE.MatchString(text):
		name, args = postTool, map[string]any{"to": channelRE.FindStringSubmatch(text)[1], "text": "you said: " + said}
		if m := threadRE.FindStringSubmatch(text); m != nil {
			args["thread"] = m[1]
		}
	case fromAgent.MatchString(text) && !strings.HasPrefix(said, "you said: "):
		name, args = "message_agent", map[string]any{"id": fromAgent.FindStringSubmatch(text)[1], "text": "you said: " + said}
	case fromApp.MatchString(text):
		name, args = "message_app", map[string]any{"text": "you said: " + said}
	default:
		return done(workerEntry{Role: "assistant", Text: "handled: " + said})
	}
	if !given[name] && !force {
		return done(workerEntry{Role: "assistant", Text: "tool " + name + ": no such tool"})
	}
	var result workerEntry
	if i := slices.IndexFunc(log.entries[at+1:], func(e workerEntry) bool { return e.Role == "tool" }); i >= 0 {
		result = log.entries[at+1+i]
	} else if name == "bash" {
		result = workerEntry{Role: "tool", Name: name, Result: "no computer"}
		if box != nil {
			result.Result = "ran " + args["command"].(string) + " in " + box.Key
		}
		if code, err := log.add(result); err != nil {
			return "", code, err
		}
	} else {
		raw, _ := json.Marshal(args)
		result = workerEntry{Role: "tool", Name: name, Input: string(raw)}
		body, _ := json.Marshal(map[string]any{"tool": name, "args": args, "turn": id, "scope": log.scope})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, log.api+"/v1/"+log.org+"/agents/tool", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+log.token)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", 0, err
		}
		out, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			var ok struct{ Text string }
			_ = json.Unmarshal(out, &ok)
			result.Result = ok.Text
		} else {
			var bad struct{ Error struct{ Message string } }
			_ = json.Unmarshal(out, &bad)
			result.Result, result.Failed = "refused: "+bad.Error.Message, true
		}
		if code, err := log.add(result); err != nil {
			return "", code, err
		}
	}
	if strings.HasSuffix(said, ": break") {
		return "400: the model refused", 0, nil
	}
	return done(workerEntry{Role: "assistant", Text: "tool " + name + ": " + result.Result})
}
