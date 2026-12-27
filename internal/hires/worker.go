package hires

import (
	"bytes"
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

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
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

func workerModel(m Model) modelSpec { return modelSpec{m.Provider, m.Model, m.BaseURL} }

type turnRequest struct {
	Replay     []string `json:"steer_replay,omitempty"`
	Scope      string   `json:"scope,omitempty"`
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
	Repos    []extensionapi.RepoClone `json:"github,omitempty"`
	Key      string                   `json:"key,omitempty"`
	Template string                   `json:"template,omitempty"`
	Error    string                   `json:"error,omitempty"`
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

func (e *workerError) Is(target error) bool { return e.Written && target == extensionapi.ErrWritten }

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
		return errors.New("this server has no worker for hires: set CONTEXT_DROP_AGENTS_WORKER to the address of one (see hires-worker)")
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
		return &workerError{Status: res.StatusCode, Message: oneLine(firstOf(fail.Error, string(raw)), 300), Code: fail.Code, Written: fail.Written}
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
func (e *Ext) check(ctx context.Context, m Model, key string) error {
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

// prepareInput binds one claimed input to verified authority and the payer.
// It does not drive or wait for model execution. The lease transport only
// publishes this envelope after the worker requests the next context.
func (r *runner) prepareInput(ctx context.Context, j job, token string) (a inputAttempt, refused string, err error) {
	a.job = j
	try := j.Tries
	st, err := r.get()
	if err != nil {
		return a, "", err

	}
	a.with = st.thinking()
	if !st.hosts(token) || st.Turn != j.ID || st.turnJob() == nil || st.turnJob().Tries != try || j.Scope == "" || st.inputScope(j) != j.Scope {
		return a, "the input’s authorization context changed", nil
	}
	if j.Requester != "" || j.OrgKey != "" {
		if ok, err := r.e.currentMember(r.org, j); err != nil {
			return a, "", err
		} else if !ok {
			return a, "the sender's org membership changed", nil
		}
	}
	tools, refused := r.e.turnTools(ctx, r.org, st, j)
	if refused != "" {
		return a, refused, nil

	}
	var model Model
	var key string
	sender := st.ModelFrom == senderPlan || j.Grant != nil
	if sender {
		model, key, err = r.senderConfig(ctx, st, j)
	} else {
		model, key, err = r.e.config(ctx, r.org, st)
	}
	if err != nil {
		if sender && (ctx.Err() != nil || errors.Is(err, errSenderUnavailable)) {
			return a, "", err
		}
		return a, err.Error(), nil
	}
	connected, _ := r.e.host.RepoConnected(r.org)
	var hold string
	req := turnRequest{Scope: j.Scope, SenderPlan: sender, Org: r.org, Agent: st.workerKey(), ID: j.ID, Text: j.Text, API: r.e.api(), Token: token,
		Model: workerModel(model), Key: key, System: systemPrompt(r.org, st), Tools: r.e.toolsFor(ctx, r.org, tools)}
	// An app's message never fetches files from an external messaging source.
	if len(j.Files) > 0 && j.API == nil {
		var notes []string
		req.Images, notes = r.attached(ctx, j)
		if len(notes) > 0 {
			req.Text += "\n\n" + strings.Join(notes, "\n")
		}
	}
	if st.Sandbox {
		// Without the key its computer's tools fail, and tell the model why.
		e2b, err := r.e.e2bKey(r.org, st)
		req.Computer = &computerSpec{Key: e2b, Template: r.e.E2BTemplate}
		if err == nil && !st.ownE2B() && r.e.Computers != nil {
			// On the server's account, and billed: the message holds its time first.
			hold = holdID(r.org, st.workerKey(), j.ID, try)
			if err = r.e.Computers.Hold(ctx, r.org, hold); err != nil {
				hold = ""
				r.e.host.Log().Info("hire: its computer was refused", "org", r.org, "agent", st.Name, "why", err)
			}
			req.Computer.Metered = hold != ""
		}
		if err != nil {
			req.Computer = &computerSpec{Error: err.Error()}
		} else if connected && j.API == nil && len(st.Repos) > 0 && slices.ContainsFunc(tools, func(t string) bool { return slices.Contains(sandboxTools, t) }) {
			timed, cancel := context.WithTimeout(ctx, 15*time.Second)
			clone, err := r.e.host.RepoClone(timed, r.org, st.scopedWorkerKey(j.Scope), st.Repos)
			cancel()
			if err == nil && clone != nil {
				req.Computer.Repos = clone
				req.System = systemPrompt(r.org, st, true)
			} else if err != nil {
				r.e.host.Log().Warn("repository clone unavailable", "org", r.org, "agent", st.Name, "err", err)
			}
		}
	}
	if sender {
		// A computer reservation or a repository clone can take time. Check again
		// before dispatch and release unused time if the sender disconnected.
		checkErr := r.checkGrant(ctx, st, j)
		if checkErr == nil {
			err = r.markSenderTurn(ctx, j, try)
		}
		if err != nil || checkErr != nil {
			if hold != "" {
				r.counted(hold, new(int64), nil)
			}
			if err != nil {
				return a, "", err
			}
			if ctx.Err() != nil || errors.Is(checkErr, errSenderUnavailable) {
				return a, "", checkErr
			}
			return a, checkErr.Error(), nil
		}
	} else if j.MemberSince != "" && st.Sandbox {
		if ok, err := r.e.currentMember(r.org, j); err != nil || !ok {
			if hold != "" {
				r.counted(hold, new(int64), nil)
			}
			return a, "the sender's org membership changed", err
		}
	}
	if !sender && j.API == nil {
		// Only previously offered messages may already be in the durable log.
		for _, p := range st.runnable() {
			if p.ID == j.ID {
				continue
			}
			if !st.steered(p) || !steerable(j, p) {
				break
			}
			req.Replay = append(req.Replay, p.ID)
		}
	}
	a.request, a.hold = req, hold
	return a, "", nil
}

// counted settles a message's computer time at what the worker said it ran, or charges it in full when the
// worker said nothing, as when it failed or the message was cut off.
func (r *runner) counted(hold string, seconds *int64, failed error) {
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

// Read only this console member or this authenticated machine enrollment's
// current scope. Do not grant private reads based on a delegated Requester.
func (r *runner) transcriptFor(ctx context.Context, token string, origin *pool.Origin) ([]agents.Message, error) {
	legacy, err := r.transcript(ctx, token)
	if err != nil || origin == nil {
		return legacy, err
	}
	reader := job{Requester: origin.Owner}
	if origin.APIKey != "" {
		epoch, err := r.e.host.OrgMessageKey(r.org, origin.Owner, origin.APIKey)
		if err != nil || epoch == "" {
			return legacy, err
		}
		reader = job{OrgKey: origin.APIKey, KeyOwner: origin.Owner, MemberSince: epoch}
	} else if origin.Machine != "" {
		if !strings.HasPrefix(origin.Sender, "machine/"+origin.Machine+"/") {
			return legacy, nil
		}
		reader.Sender = origin.Sender
	}
	if reader.Requester != "" {
		_, since, ok, err := r.e.host.Member(r.org, reader.Requester)
		if err != nil {
			return nil, err
		}
		if ok && since != "" {
			reader.MemberSince = since
		} else if reader.Sender != "" {
			reader.Requester = ""
		} else {
			return legacy, nil
		}
	}
	if reader.Sender == "" && reader.Requester == "" && reader.OrgKey == "" {
		return legacy, nil
	}
	st, err := r.get()
	if err != nil || !st.ScopedWorker {
		return legacy, err
	}
	out := slices.Clone(legacy)
	if scope := st.inputScope(reader); slices.Contains(st.Scopes, scope) {
		own, err := r.transcriptOf(ctx, st, token, reader, scope)
		if err != nil {
			return nil, err
		}
		out = append(out, own...)
	}
	if origin.ConsoleRead && origin.Machine == "" && origin.APIKey == "" {
		ctx, cancel := context.WithTimeout(ctx, workerTimeout)
		defer cancel()
		for _, scope := range st.paidScopes(reader.Requester, reader.MemberSince) {
			// Always reauthorize a paid receipt in FencedLog, even on a warm worker.
			paid, err := r.readLog(ctx, st, token, reader, scope)
			if err != nil {
				return nil, err
			}
			out = append(out, paid...)
		}
	}
	slices.SortStableFunc(out, func(a, b agents.Message) int { return a.Time.Compare(b.Time) })
	return out, nil
}

// heard is the hire's conversation as the worker last read it, and the place in its log it was read at.
type heard struct {
	name string
	seq  int64
	msgs []agents.Message
}

func (r *runner) transcript(ctx context.Context, token string) ([]agents.Message, error) {
	st, err := r.get()
	if err != nil {
		return nil, err
	}
	return r.transcriptOf(ctx, st, token, job{}, "")
}

// Reuse only a copy of the exact same authorized journal and head at most
// once across scopes. transcriptFor establishes the reader before calling this.
func (r *runner) transcriptOf(ctx context.Context, st hire, token string, reader job, scope string) ([]agents.Message, error) {
	select {
	case r.reading <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-r.reading }()
	name := st.scopedLog(scope)
	cache := &r.heard
	if scope != "" {
		cache = &r.privateHeard
	}
	// A cached read from another hosting lease does not survive a takeover.
	key := name + "/" + hostOf(token)
	head, headErr := r.e.host.Head(name, r.org)
	if h := *cache; headErr == nil && h != nil && h.name == key && h.seq == head {
		return h.msgs, nil
	}
	msgs, err := r.readLog(ctx, st, token, reader, "")
	if err != nil {
		return nil, err
	}
	if headErr == nil {
		*cache = &heard{name: key, seq: head, msgs: msgs}
	}
	return msgs, nil
}

// Read ahead only for the completed input's own verified history.
func (r *runner) warm(ctx context.Context, st hire, reader job) {
	r.mu.Lock()
	token := r.token
	r.mu.Unlock()
	var err error
	if reader.Scope == "" {
		_, err = r.transcript(ctx, token)
	} else {
		_, err = r.transcriptOf(ctx, st, token, reader, reader.Scope)
	}
	if err != nil && ctx.Err() == nil {
		r.log().Debug("hire: its conversation was not read ahead", "err", err)
	}
}

// transcriptEntries is how many of its latest entries a hire's conversation is read back as.
const transcriptEntries = 400

// readLog is what the worker reads of the hire's conversation, from its log.
func (r *runner) readLog(ctx context.Context, st hire, token string, reader job, paidScope string) ([]agents.Message, error) {
	model, err := r.e.modelOf(st)
	if err != nil {
		return nil, pool.Errorf("failed", "%v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, workerTimeout)
	defer cancel()
	var res struct {
		Entries []struct {
			Role   string    `json:"role"`
			Text   string    `json:"text"`
			Time   time.Time `json:"time"`
			Name   string    `json:"name"`
			Input  string    `json:"input"`
			Result string    `json:"result"`
			Failed bool      `json:"failed"`
		} `json:"entries"`
	}
	req := map[string]any{"org": r.org, "agent": st.workerKey(), "api": r.e.api(), "token": token, "model": workerModel(model), "limit": transcriptEntries}
	if paidScope != "" {
		req["scope"] = paidScope
		req["limit"] = 30
	}
	if reader.OrgKey != "" {
		req["reader"], req["reader_since"], req["reader_source"] = reader.KeyOwner, reader.MemberSince, "org-api/"+reader.OrgKey
	} else if reader.Requester != "" || reader.Sender != "" {
		req["reader"], req["reader_since"], req["reader_source"] = reader.Requester, reader.MemberSince, reader.Sender
	}
	if err := r.e.worker(ctx, "read", req, &res); err != nil {
		return nil, err
	}
	out := make([]agents.Message, 0, len(res.Entries))
	for _, e := range res.Entries {
		m := agents.Message{Role: e.Role, Text: e.Text, Time: e.Time}
		if e.Role == "tool" {
			m.Tool = &agents.Tool{Name: e.Name, Input: e.Input, Result: e.Result, Failed: e.Failed}
		}
		out = append(out, m)
	}
	return out, nil
}

// api is the address the worker reaches this server at.
func (e *Ext) api() string { return strings.TrimRight(firstOf(e.API, e.host.Loopback()), "/") }

// oneLine squeezes s onto one line of at most n characters.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
