package hires

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// A hire thinks on pi-durable, Pi's durable agent harness, which runs in the hires' worker (the
// hires-worker directory): a small Node service that is deployed on its own and serves every org's
// hires. The server asks it to run one message to its end, or to read a hire's transcript, and the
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

type turnRequest struct {
	SteerUntil int64    `json:"steer_until,omitempty"`
	Replay     []string `json:"steer_replay,omitempty"`
	SenderPlan bool     `json:"sender_plan,omitempty"`
	Org        string   `json:"org"`
	Agent      string   `json:"agent"`
	// ID names the message: one sent twice runs once.
	ID   string `json:"id"`
	Text string `json:"text"`
	// API is where the worker reaches this server, and Token is the hire's own credential there.
	API    string     `json:"api"`
	Token  string     `json:"token"`
	Model  modelSpec  `json:"model"`
	Key    string     `json:"key"`
	System string     `json:"system"`
	Tools  []toolSpec `json:"tools"`
	// Computer is set for a hire that has a computer of its own, whose tools the worker runs.
	Computer *computerSpec `json:"computer,omitempty"`
	// Images are the images the message came with, given to the model with its text.
	Images []imageSpec `json:"images,omitempty"`
}

// computerSpec is the E2B account a hire's computer is in, and the template it is made from (empty for
// E2B's base image), or why the server has no key for it.
type computerSpec struct {
	Repos    []sdk.RepoClone `json:"github,omitempty"`
	Key      string          `json:"key,omitempty"`
	Template string          `json:"template,omitempty"`
	Error    string          `json:"error,omitempty"`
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
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agents-Token", e.WorkerToken)
	// A worker on Cloud Run takes only calls from a service account allowed to invoke it.
	if u, err := url.Parse(e.Worker); err == nil && strings.HasSuffix(u.Hostname(), ".run.app") {
		tok, err := e.identity(ctx, u.Scheme+"://"+u.Host)
		if err != nil {
			return fmt.Errorf("signing in to the hires' worker: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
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
	idCache = map[string]struct {
		token string
		until time.Time
	}{}
)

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
	idCache[audience] = struct {
		token string
		until time.Time
	}{tok, time.Now().Add(45 * time.Minute)}
	return tok, nil
}

// check asks the model one short question, to find a wrong key, model, or endpoint when a hire is made
// rather than when someone first messages it.
func (e *Ext) check(ctx context.Context, m hireapi.Model, key string) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var res struct {
		Failed string `json:"failed"`
	}
	err := e.worker(ctx, "check", map[string]any{"model": workerModel(m), "key": key}, &res)
	switch {
	case ctx.Err() != nil:
		return errors.New("the model did not answer within 90 seconds")
	case err != nil:
		return err
	case res.Failed != "":
		return errors.New(oneLine(res.Failed, 300))
	}
	return nil
}

// checkComputer tries an E2B key, to find a wrong one when a hire is given it rather than when it
// first runs a command. refused is why E2B would not take it; err is the worker not answering, which says
// nothing about the key.
func (e *Ext) checkComputer(ctx context.Context, key string) (refused string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var res struct {
		Failed string `json:"failed"`
	}
	if err := e.worker(ctx, "computer/check", map[string]string{"key": key}, &res); err != nil {
		return "", err
	}
	return oneLine(res.Failed, 300), nil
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

// turnResult is how a message ended.
type turnResult struct {
	// failed is why there was no answer, empty when there was one.
	failed string
	// with is what the hire thought with for it, nil when that is not known: failed is not kept for a hire that has been
	// given another model since.
	with *thinking
	// confirmedSender is set when the worker confirmed the end of a message its sender's subscription paid for.
	confirmedSender bool
	// steered are the messages that joined the turn (see steer.go).
	steered []string
}

const (
	membershipChanged = "the sender's org membership changed"
	keyRevoked        = "the API key this message came with was revoked"
)

// turn gives the hire one message and waits for the worker to finish it. The worker carries on from the
// conversation's log, so a message cut off by a restart of either side is picked up where it stopped: a tool call
// that only reads is made again, any other is not, and the model is told.
func (r *runner) turn(ctx context.Context, j job, token string, try int) (turnResult, error) {
	st, err := r.get()
	if err != nil {
		return turnResult{}, err
	}
	with := st.thinking()
	failed := func(why string) (turnResult, error) { return turnResult{failed: why, with: &with}, nil }
	if ok, err := r.e.currentMember(r.org, j); err != nil {
		return turnResult{}, err
	} else if !ok && j.MemberSince != "" {
		return failed(membershipChanged)
	}
	tools, refused := r.e.turnTools(ctx, r.org, st, j)
	if refused != "" {
		return failed(refused)
	}
	var model hireapi.Model
	var key string
	sender := st.ModelFrom == senderPlan || j.Grant != nil
	if sender {
		model, key, err = r.senderConfig(ctx, st, j)
	} else {
		model, key, err = r.e.config(ctx, r.org, st)
	}
	if sender && err != nil && (ctx.Err() != nil || errors.Is(err, errSenderUnavailable)) {
		return turnResult{}, err
	}
	if err != nil {
		return failed(err.Error())
	}
	req := turnRequest{SenderPlan: sender, Org: r.org, Agent: st.workerKey(), ID: j.ID, Text: j.Text, API: r.e.api(), Token: token,
		Model: workerModel(model), Key: key, Tools: r.e.toolsFor(ctx, r.org, tools)}
	// An app's message never fetches files from an external messaging source.
	if len(j.Files) > 0 && j.API == nil {
		var notes []string
		req.Images, notes = r.e.attached(ctx, r.org, r.id(), j)
		req.Text = withNotes(req.Text, notes)
	}
	var hold string
	if st.Sandbox {
		req.Computer, hold = r.computer(ctx, st, j, tools, try)
	}
	req.System = systemPrompt(r.org, st, req.Computer != nil && req.Computer.Repos != nil)

	// Holding the computer's time and cloning repositories can take a while: whoever the message is for is checked
	// again, and a hold it no longer needs is let go.
	var accessErr error
	if sender {
		if accessErr = r.checkGrant(ctx, st, j); accessErr == nil {
			err = r.markSenderTurn(ctx, j, try)
		}
	} else if j.MemberSince != "" && st.Sandbox {
		var ok bool
		if ok, err = r.e.currentMember(r.org, j); err == nil && !ok {
			accessErr = errors.New(membershipChanged)
		}
	}
	if accessErr != nil && (ctx.Err() != nil || errors.Is(accessErr, errSenderUnavailable)) {
		err = accessErr
	}
	if err != nil || accessErr != nil {
		r.settleComputer(hold, new(int64), nil)
		if err != nil {
			return turnResult{}, err
		}
		return failed(accessErr.Error())
	}

	steers := !sender && j.API == nil
	if steers {
		req.SteerUntil = time.Now().Add(r.e.steerWindow()).UnixMilli()
		// Only previously offered messages may already be in the durable log.
		for _, p := range st.Pending {
			if p.ID == j.ID {
				continue
			}
			if !st.steered(p) || !steerable(j, p) {
				break
			}
			req.Replay = append(req.Replay, p.ID)
		}
	}
	var res struct {
		Steered []string `json:"steered"`
		Failed  string   `json:"failed"`
		// ComputerSeconds is how long a metered computer ran for the message.
		ComputerSeconds *int64 `json:"computer_seconds"`
	}
	err = r.e.worker(ctx, "turn", req, &res)
	r.settleComputer(hold, res.ComputerSeconds, err)
	if err != nil {
		if sender && ctx.Err() == nil && !errors.Is(err, sdk.ErrWritten) {
			err = errors.New("subscription worker did not confirm completion")
		}
		return turnResult{}, err
	}
	if sender && res.Failed != "" {
		res.Failed = senderTurnFailed
	}
	out := turnResult{failed: res.Failed, with: &with, confirmedSender: sender}
	if steers {
		out.steered = res.Steered
	}
	return out, nil
}

// computer is the hire's computer for one message, with the hold on its time where the org is billed for it.
// Without a key for it the computer's tools fail, and tell the model why.
func (r *runner) computer(ctx context.Context, st hire, j job, tools []string, try int) (spec *computerSpec, hold string) {
	key, err := r.e.e2bKey(r.org, st)
	if err != nil {
		return &computerSpec{Error: err.Error()}, ""
	}
	if !st.ownE2B() && r.e.Computers != nil {
		hold = holdID(r.org, st.workerKey(), j.ID, try)
		if err := r.e.Computers.Hold(ctx, r.org, hold); err != nil {
			r.e.host.Log().Info("hire: its computer was refused", "org", r.org, "agent", st.Name, "why", err)
			return &computerSpec{Error: err.Error()}, ""
		}
	}
	spec = &computerSpec{Key: key, Template: r.e.E2BTemplate, Metered: hold != ""}
	usesComputer := slices.ContainsFunc(tools, func(t string) bool { return slices.Contains(sandboxTools, t) })
	if connected, _ := r.e.host.RepoConnected(r.org); !connected || j.API != nil || len(st.Repos) == 0 || !usesComputer {
		return spec, hold
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if spec.Repos, err = r.e.host.RepoClone(ctx, r.org, st.workerKey(), st.Repos); err != nil {
		spec.Repos = nil
		r.e.host.Log().Warn("repository clone unavailable", "org", r.org, "agent", st.Name, "err", err)
	}
	return spec, hold
}

// settleComputer settles a message's computer time at what the worker said it ran, or charges it in full when the
// worker said nothing, as when it failed or the message was cut off. With no hold there is nothing to count.
func (r *runner) settleComputer(hold string, seconds *int64, failed error) {
	if hold == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var err error
	if failed == nil && seconds != nil && *seconds >= 0 {
		err = r.e.Computers.Settle(ctx, r.org, hold, *seconds)
	} else {
		err = r.e.Computers.Charge(ctx, r.org, hold)
	}
	if err != nil {
		r.e.host.Log().Warn("hire: its computer time was not counted", "org", r.org, "hold", hold, "err", err)
	}
}

// holdID names one try of a message's computer time: each try is held, and billed, once.
func holdID(org, agent, job string, try int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d", org, agent, job, try)))
	return "m" + hex.EncodeToString(sum[:20])
}

// heard is the hire's conversation as the worker last read it, and the place in its log it was read at.
type heard struct {
	seq  int64
	msgs []transcriptEntry
}

// transcript is the hire's conversation. A worker with no copy of the log, as after it scaled to
// nothing, is sent the whole log and runs it, which takes seconds for a long conversation. So the runner keeps
// the last transcript with the log's place it was read at, and asks the worker again only once the log has moved
// on; reads that come at once wait for one and share it.
func (r *runner) transcript(ctx context.Context, token string) ([]transcriptEntry, error) {
	st, err := r.get()
	if err != nil {
		return nil, err
	}
	select {
	case r.reading <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-r.reading }()
	// The place is taken before the worker reads: it reads at least that far, so a transcript is never kept as
	// newer than it is. A place that could not be taken keeps nothing, and the worker is asked.
	head, headErr := r.e.host.Head(st.logName(), r.org)
	if h := r.heard; headErr == nil && h != nil && h.seq == head {
		return h.msgs, nil
	}
	msgs, err := r.readLog(ctx, st, token)
	if err != nil {
		return nil, err
	}
	if headErr == nil {
		r.heard = &heard{seq: head, msgs: msgs}
	}
	return msgs, nil
}

// warm reads the conversation before anyone asks, so the next read is answered here: as this server takes the
// hire, and after each message, while the worker still has the log open.
func (r *runner) warm(ctx context.Context) {
	r.mu.Lock()
	token := r.token
	r.mu.Unlock()
	if _, err := r.transcript(ctx, token); err != nil && ctx.Err() == nil {
		r.log().Debug("hire: its conversation was not read ahead", "err", err)
	}
}

// transcriptEntries is how many of its latest entries a hire's conversation is read back as.
const transcriptEntries = 400

// transcriptEntry is one entry of a hire's conversation as the worker reads it from the log: something said, or
// (role "tool") one tool call, or (role "compacted") the point where the conversation was compacted.
type transcriptEntry struct {
	Role   string    `json:"role"`
	Text   string    `json:"text"`
	Time   time.Time `json:"time"`
	Name   string    `json:"name"`
	Input  string    `json:"input"`
	Result string    `json:"result"`
	Failed bool      `json:"failed"`
}

// entriesOf is a hire's conversation as a read returns it.
func entriesOf(log []transcriptEntry) []pool.Entry {
	entries := make([]pool.Entry, len(log))
	for i, m := range log {
		e := pool.Entry{Type: m.Role, Text: m.Text}
		if !m.Time.IsZero() {
			e.Time = m.Time.UTC().Format(time.RFC3339Nano)
		}
		switch m.Role {
		case "tool":
			e.Text, e.Name, e.Input, e.Result, e.Failed = "", m.Name, m.Input, m.Result, m.Failed
		case "compacted":
			e.Text, e.Summary = "", m.Text
		}
		entries[i] = e
	}
	return entries
}

// readLog is what the worker reads of the hire's conversation, from its log.
func (r *runner) readLog(ctx context.Context, st hire, token string) ([]transcriptEntry, error) {
	model, err := r.e.modelOf(st)
	if err != nil {
		return nil, pool.Errorf("failed", "%v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, workerTimeout)
	defer cancel()
	var res struct {
		Entries []transcriptEntry `json:"entries"`
	}
	req := map[string]any{"org": r.org, "agent": st.workerKey(), "api": r.e.api(), "token": token, "model": workerModel(model), "limit": transcriptEntries}
	if err := r.e.worker(ctx, "read", req, &res); err != nil {
		return nil, err
	}
	return res.Entries, nil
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
