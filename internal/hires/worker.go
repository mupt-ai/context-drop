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

const (
	workerTimeout     = 2 * time.Minute
	transcriptEntries = 400
)

type toolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Schema      map[string]any `json:"schema,omitempty"`
	Safe        bool           `json:"safe,omitempty"`
}

type modelSpec struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	BaseURL  string `json:"base_url,omitempty"`
}

func workerModel(m Model) modelSpec { return modelSpec{m.Provider, m.Model, m.BaseURL} }

type turnRequest struct {
	Replay     []string `json:"replay,omitempty"`
	Scope      string   `json:"scope,omitempty"`
	SenderPlan bool     `json:"sender_plan,omitempty"`
	Org        string   `json:"org"`
	Agent      string   `json:"agent"`
	inputSpec
	API      string        `json:"api"`
	Token    string        `json:"token"`
	Model    modelSpec     `json:"model"`
	Key      string        `json:"key"`
	System   string        `json:"system"`
	Tools    []toolSpec    `json:"tools"`
	Computer *computerSpec `json:"computer,omitempty"`
}

type computerSpec struct {
	Repos    []extensionapi.RepoClone `json:"github,omitempty"`
	Key      string                   `json:"key,omitempty"`
	Template string                   `json:"template,omitempty"`
	Error    string                   `json:"error,omitempty"`
	Metered  bool                     `json:"metered,omitempty"`
}

type workerError struct {
	Status  int
	Message string
	Code    string
	Written bool
}

func (e *workerError) Error() string {
	return fmt.Sprintf("the hires' worker answered %d: %s", e.Status, e.Message)
}
func (e *workerError) Is(target error) bool { return e.Written && target == extensionapi.ErrWritten }

func (e *Ext) off() bool { return e.Worker == "" }

func (e *Ext) httpClient() *http.Client {
	if e.HTTP != nil {
		return e.HTTP
	}
	return http.DefaultClient
}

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

func (e *Ext) worker(ctx context.Context, path string, in, out any) error {
	if e.off() {
		return errors.New("this server has no worker for hires: set CONTEXT_DROP_AGENTS_WORKER to the address of one (see hires/README.md)")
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
			Error, Code string
			Written     bool
		}
		_ = json.Unmarshal(raw, &fail)
		return &workerError{Status: res.StatusCode, Message: oneLine(firstOf(fail.Error, string(raw)), 300), Code: fail.Code, Written: fail.Written}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

type cachedID struct {
	token string
	until time.Time
}

var (
	idMu    sync.Mutex
	idCache = map[string]cachedID{}
)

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

func (e *Ext) workerCheck(ctx context.Context, timeout time.Duration, path string, in any) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var res struct{ Failed string }
	err := e.worker(ctx, path, in, &res)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return oneLine(res.Failed, 300), err
}

func (e *Ext) check(ctx context.Context, m Model, key string) error {
	failed, err := e.workerCheck(ctx, 90*time.Second, "check", map[string]any{"model": workerModel(m), "key": key})
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("the model did not answer within 90 seconds")
	}
	if err == nil && failed != "" {
		return errors.New(failed)
	}
	return err
}

func (e *Ext) checkComputer(ctx context.Context, key string) (string, error) {
	return e.workerCheck(ctx, 30*time.Second, "computer/check", map[string]string{"key": key})
}

func (e *Ext) forgetWorker(org string, c hire) {
	if !e.off() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = e.worker(ctx, "forget", map[string]string{"org": org, "agent": c.workerKey()}, nil)
	}
}

func (r *runner) prepareInput(ctx context.Context, st hire, j job, token string) (a inputAttempt, refused string, err error) {
	a.job, a.with = j, st.thinking()
	if j.Scope == "" || st.inputScope(j) != j.Scope {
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
	sender := st.ModelFrom == senderPlan || j.Grant != nil
	classifySender := func(err error) (inputAttempt, string, error) {
		if ctx.Err() != nil || errors.Is(err, errSenderUnavailable) {
			return a, "", err
		}
		return a, err.Error(), nil
	}
	var model Model
	var key string
	if sender {
		model, key, err = r.senderConfig(ctx, st, j)
	} else {
		model, key, err = r.e.config(ctx, r.org, st)
	}
	if err != nil {
		if sender {
			return classifySender(err)
		}
		return a, err.Error(), nil
	}
	req := turnRequest{
		Scope: j.Scope, SenderPlan: sender, Org: r.org, Agent: st.workerKey(),
		inputSpec: r.input(ctx, j), API: r.e.api(), Token: token,
		Model: workerModel(model), Key: key, System: systemPrompt(r.org, st),
		Tools: r.e.toolsFor(ctx, r.org, tools),
	}
	var hold string
	if st.Sandbox {
		e2b, err := r.e.e2bKey(r.org, st)
		req.Computer = &computerSpec{Key: e2b, Template: r.e.E2BTemplate}
		if err == nil && !st.ownE2B() && r.e.Computers != nil {
			hold = holdID(r.org, st.workerKey(), j.ID, j.Tries)
			if err = r.e.Computers.Hold(ctx, r.org, hold); err != nil {
				hold = ""
				r.log().Info("hire: its computer was refused", "why", err)
			}
			req.Computer.Metered = hold != ""
		}
		if err != nil {
			req.Computer = &computerSpec{Error: err.Error()}
		} else if ok, _ := r.e.host.RepoConnected(r.org); ok && j.API == nil && len(st.Repos) > 0 && slices.ContainsFunc(tools, func(t string) bool { return slices.Contains(sandboxTools, t) }) {
			timed, cancel := context.WithTimeout(ctx, 15*time.Second)
			clone, err := r.e.host.RepoClone(timed, r.org, st.workerKey()+"/scope/"+j.Scope, st.Repos)
			cancel()
			if err == nil && clone != nil {
				req.Computer.Repos, req.System = clone, systemPrompt(r.org, st, true)
			} else if err != nil {
				r.log().Warn("repository clone unavailable", "err", err)
			}
		}
	}
	releaseHold := func() {
		if hold != "" {
			r.counted(hold, new(int64), nil)
		}
	}
	if sender {
		if checkErr := r.checkGrant(ctx, st, j); checkErr != nil {
			releaseHold()
			return classifySender(checkErr)
		}
		if err = r.markSenderTurn(ctx, j, j.Tries); err != nil {
			releaseHold()
			return a, "", err
		}
	} else if j.MemberSince != "" && st.Sandbox {
		if ok, err := r.e.currentMember(r.org, j); err != nil || !ok {
			releaseHold()
			return a, "the sender's org membership changed", err
		}
	}
	if !sender && j.API == nil {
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
		r.log().Warn("hire: its computer time was not counted", "hold", hold, "err", err)
	}
}

func holdID(org, agent, job string, try int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d", org, agent, job, try)))
	return "m" + hex.EncodeToString(sum[:20])
}

func (r *runner) transcriptFor(ctx context.Context, token string, origin *pool.Origin) ([]agents.Message, error) {
	st, err := r.get()
	if err != nil {
		return nil, err
	}
	legacy, err := r.transcriptOf(ctx, st, token, job{}, "")
	if err != nil || origin == nil {
		return legacy, err
	}
	var reader job
	switch {
	case origin.APIKey != "":
		epoch, err := r.e.host.OrgMessageKey(r.org, origin.Owner, origin.APIKey)
		if err != nil || epoch == "" {
			return legacy, err
		}
		reader = job{OrgKey: origin.APIKey, KeyOwner: origin.Owner, MemberSince: epoch}
	case origin.Machine != "":
		if !strings.HasPrefix(origin.Sender, "machine/"+origin.Machine+"/") {
			return legacy, nil
		}
		reader = job{Requester: origin.Owner, Sender: origin.Sender}
	default:
		if origin.Owner == "" {
			return legacy, nil
		}
		reader = job{Requester: origin.Owner}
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
	out := slices.Clone(legacy)
	if scope := st.inputScope(reader); slices.Contains(st.Scopes, scope) {
		own, err := r.transcriptOf(ctx, st, token, reader, scope)
		if err != nil {
			return nil, err
		}
		out = append(out, own...)
	}
	if origin.ConsoleRead && origin.Machine == "" && origin.APIKey == "" {
		for _, scope := range st.paidScopes(reader.Requester, reader.MemberSince) {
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

type heard struct {
	name string
	seq  int64
	msgs []agents.Message
}

func (r *runner) transcriptOf(ctx context.Context, st hire, token string, reader job, scope string) ([]agents.Message, error) {
	select {
	case r.reading <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-r.reading }()
	name, cache := st.scopedLog(scope), &r.heard
	if scope != "" {
		cache = &r.privateHeard
	}
	key := name + "/" + hostOf(token)
	head, headErr := r.e.host.Head(name, r.org)
	if h := *cache; headErr == nil && h != nil && h.name == key && h.seq == head {
		return h.msgs, nil
	}
	msgs, err := r.readLog(ctx, st, token, reader, "")
	if err == nil && headErr == nil {
		*cache = &heard{name: key, seq: head, msgs: msgs}
	}
	return msgs, err
}

func (r *runner) warm(ctx context.Context, st hire, reader job) {
	var err error
	if st.Name == "" {
		st, err = r.get()
	}
	if err == nil {
		_, err = r.transcriptOf(ctx, st, r.curToken(), reader, reader.Scope)
	}
	if err != nil && ctx.Err() == nil {
		r.log().Debug("hire: its conversation was not read ahead", "err", err)
	}
}

func (r *runner) readLog(ctx context.Context, st hire, token string, reader job, paidScope string) ([]agents.Message, error) {
	model, err := r.e.modelOf(st)
	if err != nil {
		return nil, pool.Errorf("failed", "%v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, workerTimeout)
	defer cancel()
	var res struct {
		Entries []struct {
			Role, Text, Name, Input, Result string
			Time                            time.Time
			Failed                          bool
		}
	}
	req := map[string]any{"org": r.org, "agent": st.workerKey(), "api": r.e.api(), "token": token, "model": workerModel(model), "limit": transcriptEntries}
	if paidScope != "" {
		req["scope"], req["limit"] = paidScope, 30
	}
	if reader.OrgKey != "" {
		req["reader"], req["reader_since"], req["reader_source"] = reader.KeyOwner, reader.MemberSince, "org-api/"+reader.OrgKey
	} else if reader.Requester != "" || reader.Sender != "" {
		req["reader"], req["reader_since"], req["reader_source"] = reader.Requester, reader.MemberSince, reader.Sender
	}
	if err := r.e.worker(ctx, "read", req, &res); err != nil {
		return nil, err
	}
	out := make([]agents.Message, len(res.Entries))
	for i, e := range res.Entries {
		out[i] = agents.Message{Role: e.Role, Text: e.Text, Time: e.Time}
		if e.Role == "tool" {
			out[i].Tool = &agents.Tool{Name: e.Name, Input: e.Input, Result: e.Result, Failed: e.Failed}
		}
	}
	return out, nil
}

func (e *Ext) api() string { return strings.TrimRight(firstOf(e.API, e.host.Loopback()), "/") }

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
