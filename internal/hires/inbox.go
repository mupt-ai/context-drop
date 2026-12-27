package hires

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

var (
	errLogAuthority = errors.New("the input no longer owns this journal")
	errNotParked    = errors.New("that input is no longer parked or cannot be archived safely")
	errArchiveFull  = errors.New("the parked-input archive is full; no input was moved")
)

type inputSpec struct {
	ID     string      `json:"id"`
	Text   string      `json:"text"`
	Images []imageSpec `json:"images,omitempty"`
}

type inputAttempt struct {
	job     job
	request turnRequest
	with    thinking
	hold    string
}

type workerInputFrame struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Status int    `json:"status,omitempty"`
	Result struct {
		Steered         []string `json:"accepted"`
		Failed          string   `json:"failed"`
		ComputerSeconds *int64   `json:"computer_seconds"`
	} `json:"result"`
}

func steerTopic(org, name string) string { return "hires/" + org + "/" + name }

func hashBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hashJSON(v any) string {
	data, _ := json.Marshal(v)
	return hashBytes(data)
}

// inputScope binds an input to its verified authority and active policy,
// advancing past any archived parked generations.
func (c hire) inputScope(j job) string {
	scope := c.baseInputScope(j)
	for gen := c.ScopeGeneration[scope]; gen != ""; gen = c.ScopeGeneration[scope] {
		scope = hashBytes([]byte(scope + "/after-archive/" + gen))
	}
	return scope
}

func (c hire) baseInputScope(j job) string {
	var auth []any
	switch {
	case j.Grant != nil:
		auth = []any{"subscription", j.Requester, j.Grant, j.ID}
	case j.API != nil:
		k := c.key(j.API.Key)
		auth = []any{"app", j.API.Key, j.API.Conversation, k != nil && k.Tools}
	case j.OrgKey != "":
		auth = []any{"org-api", j.KeyOwner, j.MemberSince, j.OrgKey}
	case j.Requester != "" && j.MemberSince != "":
		auth = []any{"member", j.Requester, j.MemberSince, j.Sender}
	case j.Requester == "" && j.Sender != "":
		auth = []any{"source", j.Sender}
	default:
		auth = []any{"isolated", j.ID}
	}
	var access map[string]machineAccessPolicy
	for name, entry := range c.MachineAccess {
		if entry.Generation != "" || entry.Grant != nil {
			if access == nil {
				access = map[string]machineAccessPolicy{}
			}
			entry.Request = nil
			access[name] = entry
		}
	}
	return hashJSON([]any{"hire-input/1", auth, c.scopePolicy, c.Model, c.ModelFrom, c.KeySealed, c.PersonalPlanAt, c.SharedPlanAt,
		c.Permissions, c.Owner, c.People, c.Sandbox, c.E2BFrom, c.E2BSealed, c.Denied, c.EnabledWrites, c.Channels, c.Repos, c.Machines, access})
}

func (c hire) scopedLog(scope string) string {
	if scope == "" {
		return c.logName()
	}
	return c.logName() + "/scope/" + scope
}

func (e *Ext) bindPolicy(st orgState, c *hire) {
	policy := []any{e.E2BTemplate}
	switch {
	case c.ModelFrom == senderPlan || c.KeySealed != "":
	case c.ModelFrom == "":
		policy = append(policy, e.Default, e.Key)
	default:
		if cr := st.Creds[c.ModelFrom]; cr != nil {
			if k := cr.Keys[c.Model.slot()]; k != nil {
				policy = append(policy, cr.Since, k.At)
				if k.Sub == nil {
					policy = append(policy, k.Model, k.Sealed)
				}
			}
		}
	}
	if c.Sandbox && c.E2BSealed == "" {
		if c.E2BFrom == "" {
			policy = append(policy, e.E2BKey)
		} else if cr := st.Creds[c.E2BFrom]; cr != nil {
			policy = append(policy, cr.Since, cr.E2BAt, cr.E2B)
		}
	}
	c.scopePolicy = hashJSON(policy)
}

func (c hire) runnable() []job {
	var blocked map[string]bool
	for _, j := range c.Pending {
		if !j.Parked {
			continue
		}
		if j.Scope == "" {
			return nil
		}
		if blocked == nil {
			blocked = map[string]bool{}
		}
		blocked[j.Scope] = true
	}
	if blocked == nil {
		return c.Pending
	}
	var ready []job
	for _, j := range c.Pending {
		if !blocked[j.Scope] && !blocked[c.inputScope(j)] {
			ready = append(ready, j)
		}
	}
	return ready
}

func (r *runner) park(j job) error {
	return r.update(func(c *hire) error {
		head := c.turnJob()
		if head == nil || head.ID != j.ID || head.Tries != j.Tries || head.Scope != j.Scope {
			return errNoAgent
		}
		head.Parked, c.Turn = true, ""
		if j.Grant != nil && c.Unsettled == j.ID && c.UnsettledScope == j.Scope && j.Scope != "" {
			c.Unsettled, c.UnsettledScope = "", ""
		}
		return nil
	})
}

func (c *hire) archiveParked(id string) error {
	i := slices.IndexFunc(c.Pending, func(p job) bool { return p.ID == id && p.Parked })
	if i < 0 || c.Turn == id {
		return errNotParked
	}
	parked := c.Pending[i]
	if active := c.turnJob(); active != nil && active.Scope == parked.Scope {
		return errNotParked
	}
	var archive []job
	for _, p := range c.Pending {
		if p.ID == id || p.Steer == id {
			archive = append(archive, p)
		}
	}
	if len(c.Archived)+len(archive) > maxPending {
		return errArchiveFull
	}
	if parked.Scope != "" {
		if c.ScopeGeneration == nil {
			c.ScopeGeneration = map[string]string{}
		}
		c.ScopeGeneration[parked.Scope] = id
	}
	c.Archived = append(c.Archived, archive...)
	c.Pending = slices.DeleteFunc(c.Pending, func(p job) bool { return p.ID == id || p.Steer == id })
	if c.Unsettled == id {
		c.Unsettled, c.UnsettledScope = "", ""
	}
	return nil
}

func (e *Ext) handleWebParked(w http.ResponseWriter, r *http.Request, caller extensionapi.WebCaller) {
	c, ok := e.webNamed(w, r, caller)
	if !ok || !webMine(w, caller, c) {
		return
	}
	if r.Method == http.MethodGet {
		type parkedInput struct {
			ID string    `json:"id"`
			At time.Time `json:"at"`
		}
		out := []parkedInput{}
		for _, j := range c.Pending {
			if j.Parked {
				out = append(out, parkedInput{ID: j.ID, At: j.At})
			}
		}
		extensionapi.WriteJSON(w, http.StatusOK, map[string]any{"agent": c.id(caller.Org), "parked": out})
		return
	}
	var in struct {
		Agent, Input string
		Confirm      bool
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if in.Agent != c.id(caller.Org) || in.Input == "" || !in.Confirm {
		bad(w, "confirm the exact hire and parked input before opening a fresh conversation")
		return
	}
	err := e.updateInbox(r.Context(), caller.Org, c.Name, func(cur *hire) error {
		if cur.id(caller.Org) != in.Agent || !mayEdit(caller, *cur) {
			return errNotParked
		}
		return cur.archiveParked(in.Input)
	})
	switch {
	case err == nil:
		e.host.Changed(r, caller.Org, caller.Name, "archived a parked input for hire "+c.Name)
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errNotParked), errors.Is(err, errArchiveFull):
		extensionapi.WriteError(w, http.StatusConflict, "conflict", err.Error())
	default:
		extensionapi.WriteError(w, http.StatusServiceUnavailable, "unavailable", "could not archive the parked input")
	}
}

func steerable(turn, waiting job) bool {
	return turn.Grant == nil && waiting.Grant == nil && turn.API == nil && waiting.API == nil &&
		waiting.OrgKey == turn.OrgKey && waiting.KeyOwner == turn.KeyOwner &&
		waiting.Requester == turn.Requester && waiting.MemberSince == turn.MemberSince &&
		waiting.Sender == turn.Sender && waiting.Tries == 0 &&
		(turn.OrgKey != "" || turn.Requester != "" || turn.Sender != "")
}

func (c hire) steered(j job) bool { return j.Steer != "" && j.Steer == c.Turn }
func (c hire) taken(j job) bool   { return j.Tries > 0 || c.steered(j) }

func (c *hire) opensSteering(turn string) bool {
	t := c.turnJob()
	return t != nil && t.Scope != "" && c.inputScope(*t) == t.Scope && turn == c.Turn &&
		c.ModelFrom != senderPlan && t.Grant == nil && t.API == nil
}

func (c *hire) steer(turn string, have []string, limit int) (out []job, changed bool) {
	if !c.opensSteering(turn) {
		return nil, false
	}
	t, ready := c.turnJob(), c.runnable()
	for i := range c.Pending {
		j := &c.Pending[i]
		if len(ready) == 0 || j.ID != ready[0].ID {
			continue
		}
		ready = ready[1:]
		if j.ID == t.ID {
			continue
		}
		if !steerable(*t, *j) || c.inputScope(*j) != t.Scope || (j.Scope != "" && j.Scope != t.Scope) {
			break
		}
		if !c.steered(*j) {
			j.Steer, j.Scope, changed = t.ID, t.Scope, true
		}
		if !slices.Contains(have, j.ID) {
			out = append(out, *j)
			if len(out) == limit {
				break
			}
		}
	}
	return out, changed
}

func (c *hire) settle(turn string, steered []string) {
	c.Pending = slices.DeleteFunc(c.Pending, func(p job) bool { return p.Steer == turn && slices.Contains(steered, p.ID) })
	for i := range c.Pending {
		if c.Pending[i].Steer == turn {
			c.Pending[i].Steer, c.Pending[i].Scope = "", ""
		}
	}
}

func (r *runner) steerOffers(ctx context.Context, ch hire, token, turn string, have []string) ([]inputSpec, error) {
	preview := ch
	preview.Pending = slices.Clone(ch.Pending)
	given, _ := preview.steer(turn, have, maxPending)
	if len(given) == 0 {
		return nil, nil
	}
	fenced := func(mark bool) error {
		return r.updateHosted(ctx, token, false, func(p *hire, check corehost.CheckMembership) error {
			t := p.turnJob()
			if !p.opensSteering(turn) || t.Scope != given[0].Scope {
				return errNoAgent
			}
			if t.MemberSince != "" {
				if ok, err := check(firstOf(t.KeyOwner, t.Requester), t.MemberSince, t.OrgKey); err != nil {
					return err
				} else if !ok {
					return errNoAgent
				}
			}
			if !mark {
				return errNoChange
			}
			marked, changed := p.steer(turn, have, len(given))
			if !slices.EqualFunc(marked, given, func(a, b job) bool { return a.ID == b.ID }) {
				return errNoAgent
			}
			if !changed {
				return errNoChange
			}
			return nil
		})
	}
	if slices.ContainsFunc(given, func(j job) bool { return len(j.Files) > 0 }) {
		if err := fenced(false); err != nil {
			return nil, err
		}
	}
	out := make([]inputSpec, len(given))
	for i, j := range given {
		out[i] = r.input(ctx, j)
	}
	if err := fenced(true); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *runner) input(ctx context.Context, j job) inputSpec {
	s := inputSpec{ID: j.ID, Text: j.Text}
	if len(j.Files) > 0 && j.API == nil {
		images, notes := r.attached(ctx, j)
		s.Images = images
		if len(notes) > 0 {
			s.Text += "\n\n" + strings.Join(notes, "\n")
		}
	}
	return s
}

func (r *runner) connectInbox(ctx context.Context) (*websocket.Conn, error) {
	u, err := url.Parse(strings.TrimRight(r.e.Worker, "/") + "/v1/agent")
	if err != nil {
		return nil, err
	}
	headers, err := r.e.workerHeaders(ctx, u)
	if err != nil {
		return nil, err
	}
	want, cancel := context.WithTimeout(ctx, workerTimeout)
	defer cancel()
	conn, _, err := websocket.Dial(want, u.String(), &websocket.DialOptions{HTTPClient: r.e.httpClient(), HTTPHeader: headers})
	if err == nil {
		conn.SetReadLimit(64 << 10)
	}
	return conn, err
}

func (r *runner) busyNow(busy bool) {
	r.mu.Lock()
	r.busy, r.active = busy, time.Now()
	r.mu.Unlock()
}

func (r *runner) serveInbox(ctx context.Context, token string, wake <-chan struct{}) {
	for ctx.Err() == nil {
		st, err := r.get()
		if err != nil && !errors.Is(err, errNoAgent) && pause(ctx, r.e.retry()) {
			continue
		}
		if err != nil || !st.hosts(token) {
			return
		}
		busy := len(st.runnable()) > 0
		r.busyNow(busy)
		if !busy {
			select {
			case <-ctx.Done():
				return
			case <-wake:
				continue
			}
		}
		conn, err := r.connectInbox(ctx)
		if err == nil {
			err = r.routeInbox(ctx, token, conn, wake)
			_ = conn.CloseNow()
		}
		if err != nil && ctx.Err() == nil {
			r.log().Warn("hire: delivery connection stopped", "err", err)
			if !pause(ctx, r.e.retry()) {
				return
			}
		}
	}
}

func (r *runner) routeInbox(ctx context.Context, token string, conn *websocket.Conn, wake <-chan struct{}) error {
	for {
		state, err := r.claim()
		if err != nil || state.Turn == "" {
			return err
		}
		j := *state.turnJob()
		if state.ModelFrom == senderPlan && state.Unsettled != "" && r.reconcileSender(ctx, state, j, token) {
			continue
		}
		prepare, stop := context.WithTimeout(ctx, r.e.turnTimeout())
		attempt, refused, err := r.prepareInput(prepare, state, j, token)
		stop()
		if err != nil {
			return err
		}
		if refused != "" {
			if j.Tries > 1 {
				return r.park(j)
			}
			r.finish(ctx, j, refused, nil, false)
			continue
		}
		if err := r.deliver(ctx, token, conn, wake, attempt); err != nil {
			return err
		}
	}
}

func (r *runner) deliver(parent context.Context, token string, conn *websocket.Conn, wake <-chan struct{}, a inputAttempt) error {
	ctx, cancel := context.WithTimeout(parent, r.e.turnTimeout())
	defer cancel()
	defer func() {
		if a.hold != "" {
			r.counted(a.hold, nil, errors.New("run receipt lost"))
		}
	}()
	write := func(frame any) error {
		until, stop := context.WithTimeout(ctx, 15*time.Second)
		defer stop()
		return wsjson.Write(until, conn, frame)
	}
	if err := write(map[string]any{"type": "input", "input": a.request}); err != nil {
		return err
	}
	var f workerInputFrame
	read := make(chan error, 1)
	go func() { read <- wsjson.Read(ctx, conn, &f) }()

	j := a.job
	var sent []string
	for handoff := false; ; {
		st, err := r.get()
		if err != nil {
			return err
		}
		if !st.hosts(token) || st.Turn != j.ID {
			return errNoAgent
		}
		if j.API != nil && st.key(j.API.Key) == nil {
			return errors.New("API key revoked while input is unresolved")
		}
		st.Pending = st.runnable()
		offers, err := r.steerOffers(ctx, st, token, j.ID, sent)
		if err != nil {
			return err
		}
		for _, offer := range offers {
			if err := write(map[string]any{"type": "input", "turn": j.ID, "scope": j.Scope, "input": offer}); err != nil {
				return err
			}
			sent = append(sent, offer.ID)
		}
		if !handoff && handoffNeeded(st, j, sent) {
			if err := write(map[string]string{"type": "handoff", "id": j.ID}); err != nil {
				return err
			}
			handoff = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		case err := <-read:
			if err != nil {
				return err
			}
			goto receipt
		}
	}
receipt:
	if f.Type != "receipt" || f.ID != j.ID || !validReceipt(a.request.Replay, sent, f.Result.Steered) {
		return errors.New("invalid worker receipt")
	}
	if f.Status == http.StatusLocked {
		return r.park(j)
	}
	if f.Status != http.StatusOK {
		return fmt.Errorf("worker did not confirm input (%d)", f.Status)
	}
	if a.hold != "" {
		r.counted(a.hold, f.Result.ComputerSeconds, nil)
		a.hold = ""
	}
	failed := oneLine(f.Result.Failed, 300)
	if a.request.SenderPlan && failed != "" {
		failed = "The subscription could not complete this input."
	}
	r.finish(parent, j, failed, &a.with, a.request.SenderPlan, f.Result.Steered...)
	r.busyNow(true)
	return nil
}

func handoffNeeded(st hire, active job, offered []string) bool {
	for _, next := range st.Pending {
		if next.ID == active.ID || slices.Contains(offered, next.ID) {
			continue
		}
		return active.Scope != st.inputScope(next) || (next.Scope != "" && next.Scope != active.Scope)
	}
	return false
}

func validReceipt(replay, sent, joined []string) bool {
	allowed := slices.Clone(replay)
	for _, id := range sent {
		if !slices.Contains(allowed, id) {
			allowed = append(allowed, id)
		}
	}
	return slices.Equal(joined, slices.DeleteFunc(allowed, func(id string) bool { return !slices.Contains(joined, id) }))
}
