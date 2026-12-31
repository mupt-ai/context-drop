// Package workertest is a stand-in for the hires' worker: it speaks the worker's protocol to a real server, and answers
// each message by a script of its own instead of a model.
package workertest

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
)

const WorkerSecret = "worker-secret"

// FakeWorker runs scripted inputs against the server’s real journal and tools.
type FakeWorker struct {
	*httptest.Server

	ReadTool string

	Stall                bool
	Stalled              chan struct{}
	Resume               chan struct{}
	Once                 sync.Once
	Down                 atomic.Int32
	Mu                   sync.Mutex
	Killed               []string
	Turns                []WorkerTurn
	Reads                atomic.Int32
	held                 chan struct{}
	turnGate             chan struct{}
	Steers, RefuseSteers atomic.Bool
	TookSteer            chan string
	OldWorker            atomic.Bool  // brings in no old chats, as a worker from before did not
	BreakReads           atomic.Int32 // how many reads of old chats fail
	Subscriptions        func(string, string, string, json.RawMessage) (int, any)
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
	ID               string
	Scope            string
	Computer         *computer
	Agent, Text, Key string
	Model            WorkerModel
	Images           []WorkerImage
	Token            string
	Tools            []string
	By               By
	Said             string
}

type WorkerImage struct {
	Data     string
	MimeType string `json:"mime_type"`
	Name     string
}

type WorkerModel struct {
	Provider, Model string
	BaseURL         string `json:"base_url"`
	ContextWindow   int    `json:"context_window"`
}

func (f *FakeWorker) Given() []WorkerTurn {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return slices.Clone(f.Turns)
}

type computer struct {
	ID, Key, Template, Error string
	Metered                  bool
}

const MeteredSeconds = 7

var (
	channelRE = regexp.MustCompile(`(?m)^to: (\S+)$`)
	channelID = regexp.MustCompile(`^[CDG][A-Z0-9]{7,}$`)
	fromAgent = regexp.MustCompile(`From agent (\S+)\.`)
	postInRE  = regexp.MustCompile(`^post in (\S+): (.*)$`)
	readRE    = regexp.MustCompile(`^read (\S+)$`)
	startRE   = regexp.MustCompile(`^start (\S+) on (\S+?)(?: in (\S+))?(?: as ([^:]+))?: (.*)$`)
	listRE    = regexp.MustCompile(`^sessions on (\S+)$`)
	fromApp   = regexp.MustCompile(`from the app "[^"]*", over the API`)
	tellRE    = regexp.MustCompile(`^tell (\S+): (.*)$`)
)

type Entry struct {
	At     time.Time `json:"at,omitzero"`
	Role   string    `json:"role"`
	Job    string    `json:"job,omitempty"`
	Text   string    `json:"text,omitempty"`
	Name   string    `json:"name,omitempty"`
	Input  string    `json:"input,omitempty"`
	Result string    `json:"result,omitempty"`
	Failed bool      `json:"failed,omitempty"`

	Images []WorkerImage `json:"images,omitempty"`

	By    By   `json:"by,omitzero"`
	First bool `json:"first,omitempty"` // the message its turn began with

	Older *Older `json:"older,omitempty"`
}

// ownEntries is reader's part of a log that holds everyone's, as services/hires/src/transcript.ts gives it.
func ownEntries(entries []Entry, reader By) (out []Entry) {
	alone := false
	for _, e := range entries {
		if e.Role == "user" {
			person, since := e.By.Person, e.By.Since
			if e.By.For != nil && reader.Sender == "" {
				person, since = e.By.For.Person, e.By.For.Since
			}
			mine := person == reader.Person && since == reader.Since
			switch {
			case reader.Sender != "":
				mine = mine && e.By.Sender == reader.Sender
			case reader.To != "":
				mine = mine && e.By.To == reader.To
			default:
				mine = mine && e.By.To != ""
			}
			alone = mine && (alone || e.First)
			if mine {
				out = append(out, e)
			}
		} else if alone {
			out = append(out, e)
		}
	}
	return out
}

func NewFakeWorker(t *testing.T, read string) *FakeWorker {
	f := &FakeWorker{ReadTool: read}
	f.Server = httptest.NewServer(http.HandlerFunc(f.ServeHTTP))
	t.Cleanup(f.Close)
	return f
}

type Log struct {
	API, Org, Token, Turn, Scope, Reader, ReaderSince, ReaderSource string
	last                                                            int64
	entries                                                         []Entry
}

func (l *Log) Call(path string, in, out any) (int, error) {
	raw, _ := json.Marshal(in)
	req, _ := http.NewRequest(http.MethodPost, l.API+"/v1/"+l.Org+"/agents/"+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+l.Token)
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

func (l *Log) load() error {
	l.last, l.entries = 0, nil
	id := ""
	for {
		var opened struct {
			Reset   bool `json:"reset"`
			More    bool `json:"more"`
			Entries []struct {
				Seq  int64  `json:"seq"`
				ID   string `json:"id"`
				Data string `json:"data"`
			} `json:"entries"`
		}
		if _, err := l.Call("log/open", map[string]any{"seq": l.last, "id": id, "turn": l.Turn, "scope": l.Scope, "reader": l.Reader, "reader_since": l.ReaderSince, "reader_source": l.ReaderSource}, &opened); err != nil {
			return err
		}
		if opened.Reset {
			return fmt.Errorf("the log changed while it was read")
		}
		for _, e := range opened.Entries {
			var en Entry
			if json.Unmarshal([]byte(e.Data), &en) == nil {
				l.entries = append(l.entries, en)
			}
			l.last, id = e.Seq, e.ID
		}
		if !opened.More {
			return nil
		}
	}
}

func (l *Log) add(en Entry) (int, error) {
	en.At = time.Now()
	data, _ := json.Marshal(en)
	code, err := l.Call("log/commit", map[string]any{"turn": l.Turn, "scope": l.Scope, "seq": l.last + 1, "id": fmt.Sprintf("e%d", l.last+1), "data": string(data), "placed": []string{en.Job}}, nil)
	if err == nil {
		l.last++
		l.entries = append(l.entries, en)
	}
	return code, err
}

func (f *FakeWorker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/agent" {
		WorkerSession(w, r, WorkerSecret, f.runInput)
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
	log := &Log{Turn: in.ID, Scope: in.Scope, API: in.API, Org: in.Org, Token: in.Token}
	if what, ok := strings.CutPrefix(r.URL.Path, "/v1/subscriptions/"); ok {
		if f.Subscriptions == nil {
			send(501, nil)
			return
		}
		code, out := f.Subscriptions(what, in.Provider, in.State, in.Credentials)
		send(code, out)
		return
	}
	switch r.URL.Path {
	case "/v1/check", "/v1/credentials/check":
		if strings.Contains(in.Key, "wrong") {
			send(http.StatusOK, map[string]string{"failed": "401: invalid x-api-key"})
			return
		}
		send(http.StatusOK, map[string]any{"failed": "", "checked": true})
	case "/v1/forget":
		send(http.StatusOK, struct{}{})
	case "/v1/computer/check":

		failed := ""
		if in.Key == "e2b-wrong" {
			failed = "401: Invalid API key"
		}
		send(http.StatusOK, map[string]string{"failed": failed})
	case "/v1/computer/kill":

		if in.Unless == "" || strings.TrimSuffix(in.Unless, "-rotated") != strings.TrimSuffix(in.Key, "-rotated") {
			f.Mu.Lock()
			f.Killed = append(f.Killed, in.Agent+" in "+in.Key)
			f.Mu.Unlock()
		}
		send(http.StatusOK, struct{}{})
	case "/v1/turn/status":
		status := "unknown"
		if in.ID == "already-done" {
			status = "done"
		}
		send(http.StatusOK, map[string]string{"status": status})
	case "/v1/read":
		log.Reader, log.ReaderSince, log.ReaderSource = in.Reader, in.ReaderSince, in.ReaderSource
		if in.Said > 0 && f.BreakReads.Add(-1) >= 0 {
			send(http.StatusInternalServerError, map[string]string{"error": "the log cannot be read"})
			return
		}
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
		type readEntry struct {
			Time   time.Time `json:"time,omitzero"`
			Role   string    `json:"role"`
			Text   string    `json:"text,omitempty"`
			Name   string    `json:"name,omitempty"`
			Input  string    `json:"input,omitempty"`
			Result string    `json:"result,omitempty"`
			Failed bool      `json:"failed,omitempty"`
			Own    bool      `json:"own,omitempty"`
		}
		entries := log.entries
		if in.Own != nil {
			entries = ownEntries(entries, *in.Own)
		}
		var out []readEntry
		for _, e := range entries {
			if in.Said > 0 && e.Role != "user" && e.Role != "assistant" && (e.Name != "send" || e.Failed) {
				continue
			}
			if e.Role == "user" || e.Role == "assistant" || e.Role == "tool" || e.Role == "compacted" || e.Role == "error" {
				out = append(out, readEntry{Time: e.At, Role: e.Role, Text: e.Text, Name: e.Name, Input: e.Input, Result: e.Result, Failed: e.Failed, Own: in.Own != nil})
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

	By     By
	Own    *By
	Unless string

	Provider, State string
	Credentials     json.RawMessage
	Model           WorkerModel
	Tools           []struct{ Name string }
	Computer        *computer
	Images          []WorkerImage
	Replay          []string `json:"replay"`
	Older           []Older  `json:"older"`
	Said            int      `json:"said"`
}

// Older is something said in an old chat, which the worker brings into the org's memory.
type Older struct {
	At           time.Time
	In, To, Text string
	You          bool
}

func (f *FakeWorker) runInput(ctx context.Context, in workerInput, offers <-chan Offer) (int, any) {
	log := &Log{Turn: in.ID, Scope: in.Scope, API: in.API, Org: in.Org, Token: in.Token}

	if f.Down.Add(-1) >= 0 {
		return http.StatusServiceUnavailable, map[string]string{"error": "the worker is starting"}
	}
	turn := WorkerTurn{ID: in.ID, Scope: in.Scope, Computer: in.Computer, Agent: in.Agent, Text: in.Text, Key: in.Key, Model: in.Model, Images: in.Images, Token: in.Token, By: in.By}
	for _, tool := range in.Tools {
		turn.Tools = append(turn.Tools, tool.Name)
	}
	f.Mu.Lock()
	index := len(f.Turns)
	f.Turns = append(f.Turns, turn)
	gate := f.turnGate
	f.Mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return 500, nil
		}
	}
	var steering *steering
	if f.Steers.Load() {
		steering = f.steer(ctx, offers, len(in.Replay))
	}
	broughtIn := len(in.Older) > 0 && !f.OldWorker.Load()
	if broughtIn {
		if err := log.load(); err != nil {
			return http.StatusInternalServerError, map[string]string{"error": err.Error()}
		}
		if !slices.ContainsFunc(log.entries, func(e Entry) bool { return e.Role == "older" }) {
			for _, l := range in.Older {
				if code, err := log.add(Entry{Role: "older", Text: l.Text, Older: &l}); err != nil {
					return code, map[string]string{"error": err.Error()}
				}
			}
		}
	}
	failed, code, err := f.turn(ctx, log, in.ID, in.Text, in.Tools, in.Computer, in.Images, in.By)
	if n := len(log.entries); n > 0 && log.entries[n-1].Role == "assistant" {
		f.Mu.Lock()
		f.Turns[index].Said = log.entries[n-1].Text
		f.Mu.Unlock()
	}
	var steered []string
	if steering != nil && err == nil {
		steered, code, err = steering.finish(log)
	} else if steering != nil {
		steering.halt()
	}
	switch {
	case code == http.StatusConflict:
		return http.StatusConflict, map[string]any{"error": "another server is writing this hire's conversation", "written": true}
	case err != nil:
		return http.StatusInternalServerError, map[string]string{"error": err.Error()}
	case in.Computer != nil && in.Computer.Metered:

		var ran int64
		if strings.Contains(in.Text, "run: ") {
			ran = MeteredSeconds
		}
		return http.StatusOK, map[string]any{"failed": failed, "computer_seconds": ran, "accepted": steered, "brought_in": broughtIn}
	default:
		return http.StatusOK, map[string]any{"failed": failed, "accepted": steered, "brought_in": broughtIn}
	}
}

type steering struct {
	f        *FakeWorker
	cancel   context.CancelFunc
	snapshot chan struct{}
	done     chan struct{}
	got      []Offer
}

func (f *FakeWorker) steer(ctx context.Context, offers <-chan Offer, replay int) *steering {
	ctx, cancel := context.WithCancel(ctx)
	s := &steering{f: f, cancel: cancel, snapshot: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		ready := sync.OnceFunc(func() { close(s.snapshot) })
		defer ready()
		for {
			if len(s.got) >= replay {
				ready()
			}
			select {
			case <-ctx.Done():
				return
			case m := <-offers:
				s.got = append(s.got, m)
				if f.TookSteer != nil {
					select {
					case f.TookSteer <- m.Text[strings.LastIndex(m.Text, "\n")+1:]:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()
	return s
}

func (s *steering) halt() { s.cancel(); <-s.done }

// Wait for replay before closing admission, even when the primary already finished.
func (s *steering) finish(log *Log) ([]string, int, error) {

	<-s.snapshot
	s.halt()
	if s.f.RefuseSteers.Load() {
		return nil, 0, nil
	}
	if err := log.load(); err != nil {
		return nil, 0, err
	}
	var took []string
	for _, m := range s.got {
		took = append(took, m.ID)
		if slices.ContainsFunc(log.entries, func(e Entry) bool { return e.Role == "user" && e.Job == m.ID }) {
			continue // the conversation took it before
		}
		if code, err := log.add(Entry{Role: "user", Job: m.ID, Text: m.Text, By: m.By}); err != nil {
			return nil, code, err
		}
		if code, err := log.add(Entry{Role: "assistant", Text: "handled: " + m.Text[strings.LastIndex(m.Text, "\n")+1:]}); err != nil {
			return nil, code, err
		}
	}
	return took, 0, nil
}

// "force" bypasses the offered tool list to exercise server-side denial.
func (f *FakeWorker) turn(ctx context.Context, log *Log, id, text string, tools []struct{ Name string }, box *computer, images []WorkerImage, by By) (failed string, code int, err error) {
	if err := log.load(); err != nil {
		return "", 0, err
	}

	at := slices.IndexFunc(log.entries, func(e Entry) bool { return e.Role == "user" && e.Job == id })
	if at < 0 {
		if code, err := log.add(Entry{Role: "user", Job: id, Text: text, Images: images, By: by, First: true}); err != nil {
			return "", code, err
		}
		at = len(log.entries) - 1
	}
	if slices.ContainsFunc(log.entries[at+1:], func(e Entry) bool { return e.Role == "assistant" }) {
		return "", 0, nil
	}
	said := text[strings.LastIndex(text, "\n")+1:]
	given := map[string]bool{}
	for _, t := range tools {
		given[t.Name] = true
	}
	done := func(e Entry) (string, int, error) {
		code, err := log.add(e)
		return "", code, err
	}
	if said == "break" {
		return "400: the model refused", 0, nil
	}
	if (said == "stall once" || said == "stall, then break") && f.Stall {
		stalled := false
		f.Once.Do(func() { stalled = true })
		if stalled {
			close(f.Stalled)
			select {
			case <-f.Resume:
			case <-ctx.Done():
				return "", 0, ctx.Err()
			}
		}
		if said == "stall, then break" {
			return "400: the model refused", 0, nil
		}
	}

	said, force := strings.CutPrefix(said, "force ")
	name, args := "", map[string]any{}
	switch m := postInRE.FindStringSubmatch(said); {
	case strings.HasPrefix(said, "app: "):
		name, args = "reply", map[string]any{"text": strings.TrimPrefix(said, "app: ")}
	case strings.HasPrefix(said, "run: "):
		name, args = "bash", map[string]any{"command": strings.TrimPrefix(said, "run: ")}
	case m != nil:
		name, args = "send", map[string]any{"to": channelID.ReplaceAllString(m[1], "slack:$0"), "text": m[2]}
	case readRE.MatchString(said):
		name, args = f.ReadTool, map[string]any{"channel": readRE.FindStringSubmatch(said)[1]}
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
			return done(Entry{Role: "assistant", Text: "bad call: " + err.Error()})
		}
	case listRE.MatchString(said):
		name, args = "list_sessions", map[string]any{"machine": listRE.FindStringSubmatch(said)[1]}
	case said == "list agents":
		name = "members"
	case said == "recall":
		var prior []string
		for _, e := range log.entries[:at] {
			if e.Role == "user" || e.Role == "older" {
				prior = append(prior, e.Text)
			}
		}
		reply := "recall: " + strings.Join(prior, " | ")
		if m := channelRE.FindStringSubmatch(text); m != nil {
			name, args = "send", map[string]any{"to": m[1], "text": reply}
		} else {
			return done(Entry{Role: "assistant", Text: reply})
		}
	case tellRE.MatchString(said):
		m := tellRE.FindStringSubmatch(said)
		name, args = "send", map[string]any{"to": m[1], "text": m[2]}
	case channelRE.MatchString(text):
		name, args = "send", map[string]any{"to": channelRE.FindStringSubmatch(text)[1], "text": "you said: " + said}
	case fromAgent.MatchString(text) && !strings.HasPrefix(said, "you said: "):

		name, args = "send", map[string]any{"to": fromAgent.FindStringSubmatch(text)[1], "text": "you said: " + said}
	case fromApp.MatchString(text):
		name, args = "reply", map[string]any{"text": "you said: " + said}
	default:
		return done(Entry{Role: "assistant", Text: "handled: " + said})
	}
	if !given[name] && !force {
		return done(Entry{Role: "assistant", Text: "tool " + name + ": no such tool"})
	}

	var result Entry
	if i := slices.IndexFunc(log.entries[at+1:], func(e Entry) bool { return e.Role == "tool" }); i >= 0 {
		result = log.entries[at+1+i]
	} else if name == "bash" {

		result = Entry{Role: "tool", Name: name, Result: "no computer"}
		if box != nil && box.Error != "" {
			result.Result = "your computer is not available: " + box.Error
		} else if box != nil {
			result.Result = "ran " + args["command"].(string) + " in " + box.Key
		}
		if code, err := log.add(result); err != nil {
			return "", code, err
		}
	} else {
		raw, _ := json.Marshal(args)
		result = Entry{Role: "tool", Name: name, Input: string(raw)}
		body, _ := json.Marshal(map[string]any{"tool": name, "args": args, "turn": id, "scope": log.Scope})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, log.API+"/v1/"+log.Org+"/agents/tool", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+log.Token)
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
	return done(Entry{Role: "assistant", Text: "tool " + name + ": " + result.Result})
}
