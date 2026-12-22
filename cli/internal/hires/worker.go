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
	Repos    []extensionapi.RepoClone `json:"github,omitempty"`
	Key      string                   `json:"key,omitempty"`
	Template string                   `json:"template,omitempty"`
	Error    string                   `json:"error,omitempty"`
	// Metered has the worker pause the computer at the end of the message, and say how long it ran.
	Metered bool `json:"metered,omitempty"`
	Prepaid bool `json:"prepaid,omitempty"`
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
	err := e.worker(ctx, "check", map[string]any{"model": modelSpec(m), "key": key}, &res)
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

// turn gives the hire one message and waits for the worker to finish it. It returns why the model could
// not answer, when it could not. The worker carries on from the conversation's log, so a message cut off
// by a restart of either side is picked up where it stopped: a tool call that only reads is made again,
// any other is not, and the model is told. with is what the hire thought with for it.
func (r *runner) turn(ctx context.Context, j job, token string, try int) (failed string, with thinking, confirmedSender bool, steered []string, err error) {
	st, err := r.get()
	if err != nil {
		return "", with, false, nil, err

	}
	with = st.thinking()
	if j.MemberSince != "" {
		if ok, err := r.e.currentMember(r.org, j); err != nil {
			return "", with, false, nil, err
		} else if !ok {
			return "the sender's org membership changed", with, false, nil, nil
		}
	}
	tools, refused := r.e.turnTools(ctx, r.org, st, j)
	if refused != "" {
		return refused, with, false, nil, nil

	}
	var model Model
	var key string
	sender := st.ModelFrom == senderPlan || j.Grant != nil
	if st.Provider == prepaid {
		if sender || j.MemberSince == "" || j.Requester == "" || (st.People == PeopleOwner && j.Requester != st.Owner) {
			return "prepaid hires require an authorized console message", with, false, nil, nil
		}
		ready, checkErr := r.e.prepaidComputerReady(ctx)
		if checkErr != nil {
			return "", with, false, nil, checkErr
		}
		if !st.Sandbox || st.ownE2B() || !ready {
			return "prepaid computer unavailable", with, false, nil, nil
		}
		// Failover can resume a queued message from the durable log. Reserve
		// that attempt separately: the former worker may still be running.
		// Inference stays deduplicated by job and request, not by try.
		model, key, err = r.e.Prepaid(r.org, st.Owner, st.workerKey(), j.ID, holdID(r.org, st.workerKey(), j.ID, try))
	} else if sender {
		model, key, err = r.senderConfig(ctx, st, j)
	} else {
		model, key, err = r.e.config(ctx, r.org, st)
	}
	if err != nil {
		if sender && (ctx.Err() != nil || errors.Is(err, errSenderUnavailable)) {
			return "", with, false, nil, err
		}
		return err.Error(), with, false, nil, nil
	}
	connected, _ := r.e.host.RepoConnected(r.org)
	var hold string
	req := turnRequest{SenderPlan: sender, Org: r.org, Agent: st.workerKey(), ID: j.ID, Text: j.Text, API: r.e.api(), Token: token,
		Model: modelSpec(model), Key: key, System: systemPrompt(r.org, st), Tools: r.e.toolsFor(ctx, r.org, tools)}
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
		if st.Provider == prepaid {
			if err != nil {
				return "prepaid computer unavailable", with, false, nil, nil
			}
			if ctx.Err() != nil {
				return "", with, false, nil, ctx.Err()
			}
			// Wait for a definite hold result even on withdrawal. Only a
			// confirmed winner may release its grant before worker dispatch.
			reserve, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			holdErr := r.e.PrepaidComputer(reserve, key, "hold", nil)
			cancel()
			if ctx.Err() != nil {
				if holdErr == nil {
					r.settlePrepaid(key, 0)
				}
				return "", with, false, nil, ctx.Err()
			}
			if holdErr != nil {
				return "Could not reserve credits. Keep $0.40 available and check the managed computer in Billing.", with, false, nil, nil
			}
			req.Computer.Metered = true
			req.Computer.Prepaid = true
		} else if err == nil && !st.ownE2B() && r.e.Computers != nil {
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
			clone, err := r.e.host.RepoClone(timed, r.org, st.workerKey(), st.Repos)
			cancel()
			if err == nil && clone != nil {
				req.Computer.Repos = clone
				req.System = systemPrompt(r.org, st, true)
			} else if err != nil {
				r.e.host.Log().Warn("repository clone unavailable", "org", r.org, "agent", st.Name, "err", err)
			}
		}
	}
	var res struct {
		Steered []string `json:"steered"`
		Failed  string   `json:"failed"`
		// ComputerSeconds is how long a metered computer ran for the message.
		ComputerSeconds *int64 `json:"computer_seconds"`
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
				return "", with, false, nil, err
			}
			if ctx.Err() != nil || errors.Is(checkErr, errSenderUnavailable) {
				return "", with, false, nil, checkErr
			}
			return checkErr.Error(), with, false, nil, nil
		}
	} else if j.MemberSince != "" && st.Sandbox {
		if ok, err := r.e.currentMember(r.org, j); err != nil || !ok {
			if hold != "" {
				r.counted(hold, new(int64), nil)
			}
			if st.Provider == prepaid {
				r.settlePrepaid(key, 0)
			}
			return "the sender's org membership changed", with, false, nil, err
		}
	}
	if !sender && st.Provider != prepaid && j.API == nil {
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
	if st.Provider == prepaid && ctx.Err() != nil {
		r.settlePrepaid(key, 0)
		return "", with, false, nil, ctx.Err()
	}
	err = r.e.worker(ctx, "turn", req, &res)
	if st.Provider == prepaid && err != nil {
		// Preserve the runner's ownership, key withdrawal and timeout handling.
		if ctx.Err() != nil || errors.Is(err, extensionapi.ErrWritten) || errors.Is(err, context.DeadlineExceeded) {
			return "", with, false, nil, err
		}
		// Do not schedule an automatic paid retry. The worker may still be
		// running, so only reconciliation may release the unresolved hold.
		return "The prepaid worker stopped responding. Check the conversation before sending again. Unreported computer time is released within about two hours.", with, false, nil, nil
	}
	if st.Provider == prepaid && res.ComputerSeconds != nil {
		r.settlePrepaid(key, *res.ComputerSeconds)
	}
	if sender && err != nil && ctx.Err() == nil && !errors.Is(err, extensionapi.ErrWritten) {
		err = errors.New("subscription worker did not confirm completion")
	}
	if sender && res.Failed != "" {
		res.Failed = "The subscription could not complete this turn."
	}
	if hold != "" {
		r.counted(hold, res.ComputerSeconds, err)
	}
	if err != nil {
		return "", with, false, nil, err
	}
	if req.SteerUntil != 0 {
		steered = res.Steered
	}
	return res.Failed, with, sender, steered, nil
}

func (r *runner) settlePrepaid(key string, seconds int64) {
	settle, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := r.e.PrepaidComputer(settle, key, "settle", &seconds); err != nil {
		r.log().Warn("prepaid computer settlement pending")
	}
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

// heard is the hire's conversation as the worker last read it, and the place in its log it was read at.
type heard struct {
	seq  int64
	msgs []agents.Message
}

// transcript is the hire's conversation. A worker with no copy of the log, as after it scaled to
// nothing, is sent the whole log and runs it, which takes seconds for a long conversation. So the runner keeps
// the last transcript with the log's place it was read at, and asks the worker again only once the log has moved
// on; reads that come at once wait for one and share it.
func (r *runner) transcript(ctx context.Context, token string) ([]agents.Message, error) {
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

// readLog is what the worker reads of the hire's conversation, from its log.
func (r *runner) readLog(ctx context.Context, st hire, token string) ([]agents.Message, error) {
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
	req := map[string]any{"org": r.org, "agent": st.workerKey(), "api": r.e.api(), "token": token, "model": modelSpec(model), "limit": 400}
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
