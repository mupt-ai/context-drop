package modsserver

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"contextdrop.dev/context-drop/mods"
)

// Service deploys, lists, inspects, and runs orgs' mods. Make one with NewService.
type Service struct {
	store *Store
	rt    *Runtime
	log   *slog.Logger
	// InstanceID uniquely identifies this mods-service process. Tokens carry it so the org server
	// accepts tokens from any live instance regardless of start order and rejects tokens from
	// stopped or crashed instances once their heartbeat expires.
	InstanceID string
	// HeartbeatEvery is how often this instance heartbeats to the org server while calls are executing.
	HeartbeatEvery time.Duration
	// APIBase optionally pins the org server URL mods call back into. When empty, each call uses the
	// api_base the org server sent with it.
	APIBase string
	// KVBase is this mods service's loopback URL that running mods call directly for KV operations.
	KVBase string
	// Secret signs stateless cdx_ mod tokens and authenticates service-to-service requests.
	Secret string
	// Timeout bounds one call.
	Timeout time.Duration

	liveMu       sync.Mutex
	shuttingDown bool
	liveCalls    map[string]liveCall
	wg           sync.WaitGroup

	beatMu   sync.Mutex
	lastBeat map[string]time.Time // org server URL → when it last took a heartbeat

	lastSweep atomic.Int64 // unix milliseconds
}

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

// Describe checks a mod's source against capabilities and returns its metadata. extTypes maps extension
// names to TypeScript declarations, which the mod imports as "@contextdrop/ext/<name>".
func (s *Service) Describe(ctx context.Context, source string, capabilities []string, extTypes map[string]string) (mods.Meta, error) {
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
	return s.put(org, author, source, meta, nil)
}

func (s *Service) put(org, author, source string, meta mods.Meta, version *time.Time) (mods.Summary, error) {
	m, err := s.store.put(org, meta, source, author, version)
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
func (s *Service) Details(ctx context.Context, org string) ([]mods.Detail, error) {
	list, err := s.List(ctx, org)
	if err != nil {
		return nil, err
	}
	usage, err := s.store.Usage(org)
	if err != nil {
		return nil, err
	}
	out := []mods.Detail{}
	for _, m := range list {
		_, src, err := s.store.Get(org, m.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, mods.Detail{Summary: m, Source: src, Usage: usage[m.Name]})
	}
	return out, nil
}

func summaryOf(m *mods.Mod, stored int64) mods.Summary {
	summary := mods.Summary{Stored: stored, Name: m.Name, Description: m.Description, Can: m.Can, Requires: m.Requires, Input: m.Input, Author: m.Author, Deployed: m.Deployed}
	// History remains readable after revoke, but the panel offers a Run button.
	if !m.Revoked {
		summary.Panel = m.Panel
	}
	return summary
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
		if !m.Revoked {
			out = append(out, summaryOf(m, stored[m.Name]))
		}
	}
	return out, nil
}

// Call runs a mod, which calls back into the org server at apiBase unless s.APIBase pins another.
func (s *Service) Call(ctx context.Context, org, name string, input json.RawMessage, caller mods.Caller, depth int, apiBase string, extTypes map[string]string) (json.RawMessage, error) {
	if depth > 4 {
		return nil, mods.Errorf("bad_request", "mods called each other more than 4 deep")
	}
	m, src, err := s.store.Get(org, name)
	if caller.PanelVersion != "" && (errors.Is(err, mods.ErrNotFound) || (err == nil && (m.Revoked || m.Panel == nil || m.Deployed.Format(time.RFC3339Nano) != caller.PanelVersion))) {
		return nil, mods.Errorf("conflict", "panel changed; refresh before running")
	}
	if errors.Is(err, mods.ErrNotFound) || (err == nil && m.Revoked) {
		return nil, mods.Errorf("not_found", "org %s has no mod %q", org, name)
	}
	if err != nil {
		return nil, err
	}
	can := map[string]bool{}
	for _, c := range m.Can {
		if !slices.Contains(caller.BlockedCaps, c) {
			can[c] = true
		}
	}
	callID := newRandomID()
	expires := time.Now().Add(s.Timeout + time.Minute)
	grant := mods.Grant{CallID: callID, InstanceID: s.InstanceID, Expires: expires, OriginHost: caller.OriginHost, OriginMachine: caller.OriginMachine, Org: org, Mod: name, Can: can, Depth: depth}
	grant.Version = m.GrantVersion()
	tok, err := mods.SignGrant(s.Secret, grant, expires)
	if err != nil {
		return nil, err
	}
	if len(input) == 0 {
		input = json.RawMessage("{}")
	}
	base := cmp.Or(s.APIBase, apiBase)
	var allowNet []string
	for _, reachable := range []string{base, s.KVBase} {
		if u, err := url.Parse(reachable); err == nil && u.Host != "" {
			allowNet = append(allowNet, u.Host)
		}
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Register this instance's heartbeat synchronously before starting Deno so callbacks are
	// authorized from the first request. Fail closed if the org server cannot record liveness.
	if err := s.ensureHeartbeat(callCtx, base); err != nil {
		return nil, mods.Errorf("unavailable", "could not register mods service heartbeat with org server: %v", err)
	}
	if !s.registerCall(callID, liveCall{cancel: cancel, apiBase: base, expires: expires}) {
		return nil, mods.Errorf("unavailable", "the mods service is shutting down")
	}
	defer s.endCall(callID)
	go s.keepBeating(callCtx, base)
	s.wg.Go(s.sweepKV)
	out, err := s.rt.exec(callCtx, src, invocation{
		Mode:   "run",
		Input:  input,
		Caller: caller,
		API:    &API{Base: base, KVBase: s.KVBase, Org: org, Token: tok},
	}, allowNet, s.Timeout, extTypes)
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
