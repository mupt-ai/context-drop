package hires

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// A hire thinks on pi-durable, Pi's durable agent harness, which runs in the hires' worker (the
// hires directory): a small Node service that is deployed on its own and serves every org's
// hires. The server pushes it a hire's messages (inbox.go), or asks it to read a hire's transcript, and the
// worker reaches back to the server for everything else, as the hire: its conversation, which the server
// keeps as a log in its database (log.go), and every tool, which the server checks and runs (tools.go).
// The one thing it reaches by itself is the hire's own computer, an E2B sandbox: the server sends the
// E2B key with each message of a hire that has one, as it sends the model's.
// The worker keeps nothing a hire needs, so any instance of it can take any hire's next message.

// workerTimeout bounds the calls that are not a message, which can take a while to start a worker.
const workerTimeout = 2 * time.Minute

// toolSpec is a tool as the worker is told of it.
type toolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Schema      map[string]any `json:"schema,omitempty"`
	// Safe says the tool only reads, so a call a restart cut off may be made again.
	Safe bool `json:"safe,omitempty"`
}

// modelSpec is the model as the worker is told of it.
type modelSpec struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	BaseURL  string `json:"base_url,omitempty"`
}

func workerModel(m hireapi.Model) modelSpec { return modelSpec{m.Provider, m.Model, m.BaseURL} }

// turnRequest is a turn as the worker is given it: the message it starts with, and all it needs to work on it.
type turnRequest struct {
	inputSpec
	// Replay are the messages offered to the turn before, which its conversation may hold already.
	Replay []string `json:"replay,omitempty"`
	// Older is what was said in the org's old chats, to be written down before the message (see older.go).
	Older []olderLine `json:"older,omitempty"`
	// Scope is the conversation the message belongs to (see scope.go).
	Scope      string `json:"scope,omitempty"`
	SenderPlan bool   `json:"sender_plan,omitempty"`
	Org        string `json:"org"`
	Agent      string `json:"agent"`
	// API is where the worker reaches this server, and Token is the hire's own credential there.
	API    string     `json:"api"`
	Token  string     `json:"token"`
	Model  modelSpec  `json:"model"`
	Key    string     `json:"key"`
	System string     `json:"system"`
	Tools  []toolSpec `json:"tools"`
	// Computer is set for a hire that has a computer of its own, whose tools the worker runs.
	Computer *computerSpec `json:"computer,omitempty"`
}

// computerSpec is the E2B account a hire's computer is in, and the template it is made from (empty for
// E2B's base image), or why the server has no key for it.
type computerSpec struct {
	// ID is what the worker finds the computer by (see hire.computerName).
	ID       string      `json:"id,omitempty"`
	Setup    []sdk.Setup `json:"setup,omitempty"`
	Key      string      `json:"key,omitempty"`
	Template string      `json:"template,omitempty"`
	Error    string      `json:"error,omitempty"`
	// Metered has the worker pause the computer at the end of the message, and say how long it ran.
	Metered bool `json:"metered,omitempty"`
}

// workerError is a refusal or failure the worker answered with.
type workerError struct {
	Status  int
	Message string
	// Code says which refusal it is, where the worker tells them apart (see its subscriptions.ts).
	Code string
	// Written says another server writes the hire's conversation.
	Written bool
}

func (e *workerError) Error() string {
	return fmt.Sprintf("the hires' worker answered %d: %s", e.Status, e.Message)
}

func (e *workerError) Is(target error) bool { return e.Written && target == sdk.ErrWritten }

// off reports whether this server has no worker, and so runs no hires.
func (e *Ext) off() bool { return e.Worker == "" }

func (e *Ext) httpClient() *http.Client {
	if e.HTTP != nil {
		return e.HTTP
	}
	return http.DefaultClient
}

// workerHeaders sign a request to the worker, at u. One on Cloud Run takes only calls from a service account allowed
// to invoke it.
func (e *Ext) workerHeaders(ctx context.Context, u *url.URL) (http.Header, error) {
	h := http.Header{"X-Agents-Token": {e.WorkerToken}}
	if strings.HasSuffix(u.Hostname(), ".run.app") {
		tok, err := e.identity(ctx, u.Scheme+"://"+u.Host)
		if err != nil {
			return nil, fmt.Errorf("signing in to the hires' worker: %w", err)
		}
		h.Set("Authorization", "Bearer "+tok)
	}
	return h, nil
}

// worker calls one of the worker's endpoints.
func (e *Ext) worker(ctx context.Context, path string, in, out any) error {
	if e.off() {
		return errNoWorker
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(e.Worker, "/")+"/v1/"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if req.Header, err = e.workerHeaders(ctx, req.URL); err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := e.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("the hires' worker did not answer: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("the hires' worker did not finish answering: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		var fail struct {
			Error   string `json:"error"`
			Code    string `json:"code"`
			Written bool   `json:"written"`
		}
		_ = json.Unmarshal(raw, &fail)
		return &workerError{Status: res.StatusCode, Message: oneLine(cmp.Or(fail.Error, string(raw)), 300), Code: fail.Code, Written: fail.Written}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

var (
	idMu    sync.Mutex
	idCache = map[string]cachedID{}
)

type cachedID struct {
	token string
	until time.Time
}

// identity returns a Google identity token for this server's service account, for a call to a Cloud Run
// service at audience.
func (e *Ext) identity(ctx context.Context, audience string) (string, error) {
	idMu.Lock()
	defer idMu.Unlock()
	if c, ok := idCache[audience]; ok && time.Now().Before(c.until) {
		return c.token, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity?audience="+url.QueryEscape(audience), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	res, err := e.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the metadata server answered %d: %s", res.StatusCode, oneLine(string(raw), 200))
	}
	tok := strings.TrimSpace(string(raw))
	idCache[audience] = cachedID{tok, time.Now().Add(45 * time.Minute)}
	return tok, nil
}

// check asks the model one short question, to find a wrong key, model, or endpoint when a hire is made
// rather than when someone first messages it.
func (e *Ext) check(ctx context.Context, m hireapi.Model, key string) error {
	refused, err := e.workerCheck(ctx, 90*time.Second, "check", map[string]any{"model": workerModel(m), "key": key})
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("the model did not answer within 90 seconds")
	case err != nil:
		return err
	case refused != "":
		return errors.New(refused)
	}
	return nil
}

// checkComputer tries an E2B key, to find a wrong one when a hire is given it rather than when it
// first runs a command.
func (e *Ext) checkComputer(ctx context.Context, key string) (refused string, err error) {
	return e.workerCheck(ctx, 30*time.Second, "computer/check", map[string]string{"key": key})
}

// workerCheck has the worker try something. refused is why it did not work; err is the worker not answering, which
// says nothing about what was tried.
func (e *Ext) workerCheck(ctx context.Context, timeout time.Duration, path string, in any) (refused string, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var res struct {
		Failed string `json:"failed"`
	}
	err = e.worker(ctx, path, in, &res)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return oneLine(res.Failed, 300), err
}

// forgetWorker tells the worker to drop what it holds of a removed hire. It is only tidiness: a hire
// made again under the name starts from the server's log.
func (e *Ext) forgetWorker(org string, c hire) {
	if e.off() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = e.worker(ctx, "forget", map[string]string{"org": org, "agent": c.workerKey()}, nil)
}

// api is the address the worker reaches this server at.
func (e *Ext) api() string { return strings.TrimRight(cmp.Or(e.API, e.host.Loopback()), "/") }

// oneLine squeezes s onto one line of at most n characters.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
