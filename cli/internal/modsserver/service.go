package modsserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"contextdrop.dev/context-drop/internal/mods"
)

// DefaultHeartbeatEvery is how often a mods-service instance heartbeats to the org server while
// calls are running so the org server can detect a crashed/SIGKILLed instance quickly.
const DefaultHeartbeatEvery = 10 * time.Second

const controlRetries = 3

var controlHTTPClient = &http.Client{Timeout: 5 * time.Second}

// liveCall tracks an in-flight Deno execution so Shutdown can cancel it and revoke its token.
type liveCall struct {
	cancel  context.CancelFunc
	apiBase string
	expires time.Time
}

// Service deploys, lists, inspects, and runs orgs' mods.
type Service struct {
	store *Store
	rt    *Runtime
	log   *slog.Logger
	// InstanceID uniquely identifies this mods-service process. Tokens carry it so the org server
	// accepts tokens from any live instance regardless of start order and rejects tokens from
	// stopped or crashed instances once their heartbeat expires.
	InstanceID string
	// HeartbeatEvery controls how often this instance heartbeats to the org server while calls
	// are executing (default DefaultHeartbeatEvery).
	HeartbeatEvery time.Duration
	// APIBase optionally pins the org server URL mods call back into. When empty, CallWithAPIBase
	// uses the api_base supplied by the authenticated org server on each Call request.
	APIBase string
	// KVBase is this mods service's loopback URL that running mods call directly for KV operations.
	KVBase string
	// Secret signs stateless cdx_ mod tokens and authenticates service-to-service requests.
	Secret string
	// Timeout bounds one call (default mods.DefaultTimeout).
	Timeout time.Duration
	// ExtensionTypes optionally supplies per-org extension TypeScript declarations when Service
	// is used directly in-process.
	ExtensionTypes func(org string) map[string]string
	// HTTP is used for outbound control notifications (e.g. token revocation and heartbeats).
	HTTP *http.Client

	liveMu       sync.Mutex
	shuttingDown bool
	liveCalls    map[string]liveCall
	wg           sync.WaitGroup

	beatMu   sync.Mutex
	lastBeat map[string]time.Time

	lastSweep atomic.Int64 // unix milliseconds
}

// SetExtensionTypesProvider registers a provider of per-org extension TypeScript modules for the mod import map.
func (s *Service) SetExtensionTypesProvider(fn func(org string) map[string]string) {
	s.ExtensionTypes = fn
}

func (s *Service) extTypesFor(org string) map[string]string {
	if s.ExtensionTypes == nil {
		return nil
	}
	return s.ExtensionTypes(org)
}

var _ mods.ModsClient = (*Service)(nil)

// NewService constructs a mods Service backed by store and Deno runtime rt.
func NewService(store *Store, rt *Runtime, apiBase, kvBase, secret string, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		store:          store,
		rt:             rt,
		log:            log,
		InstanceID:     newRandomID(),
		HeartbeatEvery: DefaultHeartbeatEvery,
		APIBase:        apiBase,
		KVBase:         kvBase,
		Secret:         secret,
		Timeout:        mods.DefaultTimeout,
		liveCalls:      map[string]liveCall{},
		lastBeat:       map[string]time.Time{},
	}
}

func newRandomID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Service) heartbeatInterval() time.Duration {
	if s.HeartbeatEvery > 0 {
		return s.HeartbeatEvery
	}
	return DefaultHeartbeatEvery
}

func (s *Service) registerCall(callID string, lc liveCall) bool {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.shuttingDown {
		return false
	}
	if s.liveCalls == nil {
		s.liveCalls = map[string]liveCall{}
	}
	s.liveCalls[callID] = lc
	s.wg.Add(1)
	return true
}

// IsCallLive reports whether a mod invocation with callID is currently executing.
func (s *Service) IsCallLive(callID string) bool {
	if callID == "" {
		return false
	}
	s.liveMu.Lock()
	_, ok := s.liveCalls[callID]
	s.liveMu.Unlock()
	return ok
}

func (s *Service) isShuttingDown() bool {
	s.liveMu.Lock()
	down := s.shuttingDown
	s.liveMu.Unlock()
	return down
}

func (s *Service) endCall(callID string) {
	s.liveMu.Lock()
	lc, ok := s.liveCalls[callID]
	if ok {
		delete(s.liveCalls, callID)
	}
	s.liveMu.Unlock()
	if !ok {
		return // already drained and revoked by Shutdown
	}
	if lc.apiBase != "" && s.Secret != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.revokeOnOrgServer(ctx, lc.apiBase, callID, lc.expires)
	}
}

// Shutdown stops accepting new calls, cancels all running Deno child processes, revokes every
// in-flight call's token and marks this instance stopped on the org server, and waits for children
// to exit, all bounded by ctx.
func (s *Service) Shutdown(ctx context.Context) {
	s.liveMu.Lock()
	s.shuttingDown = true
	inFlight := s.liveCalls
	s.liveCalls = map[string]liveCall{}
	s.liveMu.Unlock()

	for _, lc := range inFlight {
		if lc.cancel != nil {
			lc.cancel()
		}
	}

	// Collect every org-server base URL this instance has talked to so we mark ourselves stopped.
	bases := map[string]struct{}{}
	if s.APIBase != "" {
		bases[s.APIBase] = struct{}{}
	}
	for _, lc := range inFlight {
		if lc.apiBase != "" {
			bases[lc.apiBase] = struct{}{}
		}
	}
	s.beatMu.Lock()
	for base := range s.lastBeat {
		bases[base] = struct{}{}
	}
	s.beatMu.Unlock()

	var notifyWG sync.WaitGroup
	if s.Secret != "" {
		for callID, lc := range inFlight {
			if lc.apiBase == "" {
				continue
			}
			notifyWG.Add(1)
			go func(id, apiBase string, exp time.Time) {
				defer notifyWG.Done()
				_ = s.revokeOnOrgServer(ctx, apiBase, id, exp)
			}(callID, lc.apiBase, lc.expires)
		}
		if s.InstanceID != "" {
			for base := range bases {
				notifyWG.Add(1)
				go func(apiBase string) {
					defer notifyWG.Done()
					_ = s.beatOnOrgServer(ctx, apiBase, true)
				}(base)
			}
		}
	}

	done := make(chan struct{})
	go func() {
		notifyWG.Wait()
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *Service) ensureHeartbeat(ctx context.Context, apiBase string) error {
	if apiBase == "" || s.Secret == "" {
		return nil
	}
	if s.InstanceID == "" {
		return errors.New("mods service instance ID is empty")
	}
	every := s.heartbeatInterval()
	s.beatMu.Lock()
	last := s.lastBeat[apiBase]
	s.beatMu.Unlock()
	if !last.IsZero() && time.Since(last) < every/2 {
		return nil
	}
	return s.beatOnOrgServer(ctx, apiBase, false)
}

func (s *Service) runCallHeartbeat(ctx context.Context, apiBase string) {
	if apiBase == "" || s.Secret == "" || s.InstanceID == "" {
		return
	}
	every := s.heartbeatInterval()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// ensureHeartbeat logs warnings/errors on failure; keep ticking so transient
			// org-server errors recover on the next interval.
			_ = s.ensureHeartbeat(ctx, apiBase)
		}
	}
}

func (s *Service) beatOnOrgServer(parent context.Context, apiBase string, stopped bool) error {
	payload := map[string]any{
		"instance_id": s.InstanceID,
		"stopped":     stopped,
	}
	err := s.postControl(parent, apiBase, "/v1/mods/heartbeat", payload, controlRetries,
		"mods instance heartbeat", "instance", s.InstanceID, "stopped", stopped)
	if err != nil {
		return err
	}
	if !stopped {
		s.beatMu.Lock()
		if s.lastBeat == nil {
			s.lastBeat = map[string]time.Time{}
		}
		s.lastBeat[apiBase] = time.Now()
		s.beatMu.Unlock()
	}
	return nil
}

func (s *Service) revokeOnOrgServer(parent context.Context, apiBase, callID string, expires time.Time) error {
	payload := map[string]any{
		"call_id": callID,
		"expires": expires.UnixMilli(),
	}
	return s.postControl(parent, apiBase, "/v1/mods/revoke", payload, controlRetries,
		"mod call token revocation", "call_id", callID)
}

func (s *Service) postControl(parent context.Context, apiBase, path string, payload any, attempts int, what string, attrs ...any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		s.log.Error("marshaling "+what, append(attrs, "err", err)...)
		return err
	}
	cl := s.HTTP
	if cl == nil {
		cl = controlHTTPClient
	}
	endpoint := strings.TrimRight(apiBase, "/") + path
	var lastErr error
	for attempt := range attempts {
		if err := parent.Err(); err != nil {
			lastErr = err
			break
		}
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			cancel()
			s.log.Error("building "+what+" request", append(attrs, "err", err)...)
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(mods.SecretHeader, s.Secret)
		res, err := cl.Do(req)
		if err == nil {
			snippet, readErr := io.ReadAll(io.LimitReader(res.Body, 512))
			_ = res.Body.Close()
			cancel()
			if res.StatusCode >= 200 && res.StatusCode < 300 {
				return nil
			}
			msg := strings.TrimSpace(string(snippet))
			if readErr != nil && msg == "" {
				msg = readErr.Error()
			}
			lastErr = fmt.Errorf("HTTP %d: %s", res.StatusCode, msg)
			s.log.Warn(what+" failed", append(attrs, "status", res.StatusCode, "body", msg, "attempt", attempt+1)...)
		} else {
			cancel()
			lastErr = err
			s.log.Warn(what+" failed", append(attrs, "err", err, "attempt", attempt+1)...)
		}
		if attempt+1 < attempts {
			backoff := time.Duration(attempt+1) * 75 * time.Millisecond
			select {
			case <-parent.Done():
				lastErr = parent.Err()
				s.log.Error(what+" failed after retries", append(attrs, "attempts", attempt+1, "err", lastErr)...)
				return lastErr
			case <-time.After(backoff):
			}
		}
	}
	s.log.Error(what+" failed after retries", append(attrs, "attempts", attempts, "err", lastErr)...)
	return lastErr
}

// currentCan returns the mod's current capability list, or false if the mod no longer exists.
func (s *Service) currentCan(org, name string) ([]string, bool, error) {
	m, _, err := s.store.Get(org, name)
	if errors.Is(err, mods.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return m.Can, true, nil
}

func hasCapability(can []string, want string) bool {
	return slices.Contains(can, want)
}

// CallTimeout returns the configured per-call timeout.
func (s *Service) CallTimeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return mods.DefaultTimeout
}

// Describe checks a mod's source against capabilities and returns its metadata.
func (s *Service) Describe(ctx context.Context, source string, capabilities []string) (mods.Meta, error) {
	return s.DescribeWithTypes(ctx, source, capabilities, s.extTypesFor(""))
}

// DescribeWithTypes checks a mod's source against capabilities with extension TypeScript declarations
// exposed via "@contextdrop/ext/<name>" in the Deno import map.
func (s *Service) DescribeWithTypes(ctx context.Context, source string, capabilities []string, extTypes map[string]string) (mods.Meta, error) {
	if len(source) > 1<<20 {
		return mods.Meta{}, mods.Errorf("bad_request", "a mod is one file of at most 1 MB")
	}
	meta, err := s.rt.Describe(ctx, source, extTypes)
	if err != nil {
		return mods.Meta{}, mods.Errorf("bad_request", "%v", err)
	}
	return meta, mods.Check(meta, capabilities)
}

// Put stores source, which Describe said is meta, as the org's mod of that name.
func (s *Service) Put(_ context.Context, org, author, source string, meta mods.Meta) (mods.Summary, error) {
	m, err := s.store.Put(org, meta, source, author)
	if err != nil {
		return mods.Summary{}, err
	}
	s.log.Info("mod deployed", "org", org, "mod", meta.Name, "author", author)
	stored, err := s.store.Stored(org)
	return summaryOf(&m, stored[meta.Name]), err
}

// Get returns a deployed mod and its source.
func (s *Service) Get(_ context.Context, org, name string) (*mods.Mod, string, error) {
	m, src, err := s.store.Get(org, name)
	if errors.Is(err, mods.ErrNotFound) {
		return nil, "", mods.Errorf("not_found", "there is no mod %s", name)
	}
	return m, src, err
}

// History returns a mod with its past sources, newest first.
func (s *Service) History(ctx context.Context, org, name string) (mods.History, error) {
	m, src, err := s.Get(ctx, org, name)
	if err != nil {
		return mods.History{}, err
	}
	usage, err := s.store.Usage(org)
	if err != nil {
		return mods.History{}, err
	}
	stored, err := s.store.Stored(org)
	if err != nil {
		return mods.History{}, err
	}
	versions, err := s.store.Versions(org, name, 50)
	if err != nil {
		return mods.History{}, err
	}
	if len(versions) == 0 {
		versions = []mods.Version{{Author: m.Author, Deployed: m.Deployed, Source: src}}
	}
	return mods.History{Detail: mods.Detail{Summary: summaryOf(m, stored[name]), Source: src, Usage: usage[name]}, Versions: versions}, nil
}

// Delete removes the org's mod of that name and its stored data.
func (s *Service) Delete(_ context.Context, org, name string) error {
	if err := s.store.Delete(org, name); err != nil {
		if errors.Is(err, mods.ErrNotFound) {
			return mods.Errorf("not_found", "there is no mod %s", name)
		}
		return err
	}
	s.log.Info("mod removed", "org", org, "mod", name)
	return nil
}

// Details returns the org's mods with their source and call usage.
func (s *Service) Details(_ context.Context, org string) ([]mods.Detail, error) {
	list, err := s.store.List(org)
	if err != nil {
		return nil, err
	}
	usage, err := s.store.Usage(org)
	if err != nil {
		return nil, err
	}
	stored, err := s.store.Stored(org)
	if err != nil {
		return nil, err
	}
	out := []mods.Detail{}
	for _, m := range list {
		_, src, err := s.store.Get(org, m.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, mods.Detail{Summary: summaryOf(m, stored[m.Name]), Source: src, Usage: usage[m.Name]})
	}
	return out, nil
}

func summaryOf(m *mods.Mod, stored int64) mods.Summary {
	return mods.Summary{Stored: stored, Name: m.Name, Description: m.Description, Can: m.Can, Requires: m.Requires, Input: m.Input, Author: m.Author, Deployed: m.Deployed}
}

// DeleteOrg removes every mod an org has and all of their data. It is idempotent.
func (s *Service) DeleteOrg(ctx context.Context, org string) error {
	return s.store.DeleteOrg(ctx, org)
}

// List returns the org's mods.
func (s *Service) List(_ context.Context, org string) ([]mods.Summary, error) {
	list, err := s.store.List(org)
	if err != nil {
		return nil, err
	}
	stored, err := s.store.Stored(org)
	if err != nil {
		return nil, err
	}
	out := []mods.Summary{}
	for _, m := range list {
		out = append(out, summaryOf(m, stored[m.Name]))
	}
	return out, nil
}

// Call runs a mod using the service's default APIBase.
func (s *Service) Call(ctx context.Context, org, name string, input json.RawMessage, caller mods.Caller, depth int) (json.RawMessage, error) {
	return s.CallWithAPIBase(ctx, org, name, input, caller, depth, "")
}

// CallWithAPIBase runs a mod, resolving the org server callback URL from s.APIBase (if pinned) or apiBase.
func (s *Service) CallWithAPIBase(ctx context.Context, org, name string, input json.RawMessage, caller mods.Caller, depth int, apiBase string, extTypes ...map[string]string) (json.RawMessage, error) {
	if depth > 4 {
		return nil, mods.Errorf("bad_request", "mods called each other more than 4 deep")
	}
	m, src, err := s.store.Get(org, name)
	if errors.Is(err, mods.ErrNotFound) {
		return nil, mods.Errorf("not_found", "org %s has no mod %q", org, name)
	}
	if err != nil {
		return nil, err
	}
	blocked := map[string]bool{}
	for _, b := range caller.BlockedCaps {
		blocked[b] = true
	}
	can := map[string]bool{}
	for _, c := range m.Can {
		if !blocked[c] {
			can[c] = true
		}
	}
	timeout := s.CallTimeout()
	callID := newRandomID()
	expires := time.Now().Add(timeout + time.Minute)
	grant := mods.Grant{CallID: callID, InstanceID: s.InstanceID, Expires: expires, OriginHost: caller.OriginHost, OriginMachine: caller.OriginMachine, Org: org, Mod: name, Can: can, Depth: depth}
	tok, err := mods.SignGrant(s.Secret, grant, expires)
	if err != nil {
		return nil, err
	}
	if len(input) == 0 {
		input = json.RawMessage("{}")
	}
	base := s.APIBase
	if base == "" {
		base = apiBase
	}
	kvBase := s.KVBase
	if kvBase == "" {
		kvBase = base
	}
	var allowNet []string
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		allowNet = append(allowNet, u.Host)
	}
	if u, err := url.Parse(kvBase); err == nil && u.Host != "" {
		allowNet = append(allowNet, u.Host)
	}
	var types map[string]string
	if len(extTypes) > 0 && len(extTypes[0]) > 0 {
		types = extTypes[0]
	} else {
		types = s.extTypesFor(org)
	}
	if s.isShuttingDown() {
		return nil, mods.Errorf("unavailable", "the mods service is shutting down")
	}
	callCtx, cancel := context.WithCancel(ctx)
	// Register this instance's heartbeat synchronously before starting Deno so callbacks are
	// authorized from the first request. Fail closed if the org server cannot record liveness.
	if err := s.ensureHeartbeat(callCtx, base); err != nil {
		cancel()
		return nil, mods.Errorf("unavailable", "could not register mods service heartbeat with org server: %v", err)
	}
	if !s.registerCall(callID, liveCall{cancel: cancel, apiBase: base, expires: expires}) {
		cancel()
		return nil, mods.Errorf("unavailable", "the mods service is shutting down")
	}
	defer func() {
		cancel()
		s.endCall(callID)
		s.wg.Done()
	}()
	go s.runCallHeartbeat(callCtx, base)
	s.wg.Go(s.sweepKV)
	out, err := s.rt.exec(callCtx, src, invocation{
		Mode:   "run",
		Input:  input,
		Caller: caller,
		API:    &API{Base: base, KVBase: kvBase, Org: org, Token: tok},
	}, allowNet, timeout, types)
	// Every run counts, however it ends; a count that cannot be kept never fails the call.
	if cerr := s.store.Count(org, name, err != nil); cerr != nil {
		s.log.Warn("counting a mod call", "org", org, "mod", name, "err", cerr)
	}
	var modErr *ErrMod
	if errors.As(err, &modErr) {
		return nil, mods.Errorf("mod_failed", "%s: %s", name, modErr.Message)
	}
	return out, err
}

// KV runs a key-value operation for the mod a verified token belongs to.
func (s *Service) KV(g mods.Grant, op, key string, value, expected json.RawMessage, ttl time.Duration) (json.RawMessage, bool, error) {
	return s.store.KV(g.Org, g.Mod, op, key, value, expected, ttl)
}

// ListKV lists the key-value entries of the mod a verified token belongs to.
func (s *Service) ListKV(g mods.Grant, in KVList) (KVPage, error) {
	return s.store.ListKV(g.Org, g.Mod, in)
}

// sweepEvery is how often expired key-value entries are deleted.
const sweepEvery = 10 * time.Minute

// sweepKV deletes expired key-value entries if none were for sweepEvery. Calls run it, not a timer: a
// server may only have a CPU while it is answering one.
func (s *Service) sweepKV() {
	now := time.Now().UnixMilli()
	last := s.lastSweep.Load()
	if now-last < sweepEvery.Milliseconds() || !s.lastSweep.CompareAndSwap(last, now) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if n, err := s.store.SweepKV(ctx); err != nil {
		s.log.Warn("deleting expired mod data", "err", err)
	} else if n > 0 {
		s.log.Info("deleted expired mod data", "entries", n)
	}
}
