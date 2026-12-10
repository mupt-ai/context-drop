package modsserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/mods"
)

// Service deploys, lists, inspects, and runs orgs' mods.
type Service struct {
	store *Store
	rt    *Runtime
	log   *slog.Logger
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
	// HTTP is used for outbound control notifications (e.g. token revocation to the org server).
	HTTP *http.Client

	liveMu    sync.Mutex
	liveCalls map[string]struct{}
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
		store:     store,
		rt:        rt,
		log:       log,
		APIBase:   apiBase,
		KVBase:    kvBase,
		Secret:    secret,
		Timeout:   mods.DefaultTimeout,
		liveCalls: map[string]struct{}{},
	}
}

func newCallID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Service) registerCall(callID string) {
	s.liveMu.Lock()
	if s.liveCalls == nil {
		s.liveCalls = map[string]struct{}{}
	}
	s.liveCalls[callID] = struct{}{}
	s.liveMu.Unlock()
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

func (s *Service) endCall(callID, apiBase string, expires time.Time) {
	s.liveMu.Lock()
	delete(s.liveCalls, callID)
	s.liveMu.Unlock()
	if apiBase != "" && s.Secret != "" {
		s.revokeOnOrgServer(apiBase, callID, expires)
	}
}

func (s *Service) revokeOnOrgServer(apiBase, callID string, expires time.Time) {
	body, err := json.Marshal(map[string]any{
		"call_id": callID,
		"expires": expires.UnixMilli(),
	})
	if err != nil {
		return
	}
	cl := s.HTTP
	if cl == nil {
		cl = &http.Client{Timeout: 5 * time.Second}
	}
	endpoint := strings.TrimRight(apiBase, "/") + "/v1/mods/revoke"
	for attempt := range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			cancel()
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(mods.SecretHeader, s.Secret)
		res, err := cl.Do(req)
		cancel()
		if err == nil {
			_ = res.Body.Close()
			if res.StatusCode >= 200 && res.StatusCode < 300 {
				return
			}
			s.log.Warn("revoking mod call token on org server", "call_id", callID, "status", res.StatusCode, "attempt", attempt+1)
		} else {
			s.log.Warn("revoking mod call token on org server", "call_id", callID, "err", err, "attempt", attempt+1)
		}
		if attempt == 0 {
			time.Sleep(100 * time.Millisecond)
		}
	}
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
	return summaryOf(&m), nil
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
	versions, err := s.store.Versions(org, name, 50)
	if err != nil {
		return mods.History{}, err
	}
	if len(versions) == 0 {
		versions = []mods.Version{{Author: m.Author, Deployed: m.Deployed, Source: src}}
	}
	return mods.History{Detail: mods.Detail{Summary: summaryOf(m), Source: src, Usage: usage[name]}, Versions: versions}, nil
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
	out := []mods.Detail{}
	for _, m := range list {
		_, src, err := s.store.Get(org, m.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, mods.Detail{Summary: summaryOf(m), Source: src, Usage: usage[m.Name]})
	}
	return out, nil
}

func summaryOf(m *mods.Mod) mods.Summary {
	return mods.Summary{Name: m.Name, Description: m.Description, Can: m.Can, Requires: m.Requires, Input: m.Input, Author: m.Author, Deployed: m.Deployed}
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
	out := []mods.Summary{}
	for _, m := range list {
		out = append(out, summaryOf(m))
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
	can := map[string]bool{}
	for _, c := range m.Can {
		if c == "github" {
			c = "github:read"
		} // Grants stored before the split were read-only.
		if c != "github:write" || !caller.BlockGitHubWrite {
			can[c] = true
		}
	}
	timeout := s.CallTimeout()
	callID := newCallID()
	expires := time.Now().Add(timeout + time.Minute)
	grant := mods.Grant{CallID: callID, Expires: expires, OriginHost: caller.OriginHost, OriginMachine: caller.OriginMachine, Org: org, Mod: name, Can: can, Depth: depth}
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
	s.registerCall(callID)
	defer s.endCall(callID, base, expires)
	out, err := s.rt.exec(ctx, src, invocation{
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
func (s *Service) KV(g mods.Grant, op, key string, value, expected json.RawMessage) (json.RawMessage, bool, error) {
	return s.store.KV(g.Org, g.Mod, op, key, value, expected)
}
