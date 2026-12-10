package mods

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/db"
)

// Capabilities a mod may list in `can`.
var capabilities = []string{"list", "read", "send", "call", "kv", "slack", "linear", "github:read", "github:write"}

// Reserved are names no mod can take: `cdrop claude` and the rest start that agent, and a
// built-in command always wins over a mod, so a mod by one of these names could never be run by it.
var Reserved = []string{"claude", "codex", "pi", "opencode", "muse", "agy"}

// Caller is who a mod call is for.
type Caller struct {
	OriginHost       string `json:"-"`
	OriginMachine    string `json:"-"`
	BlockGitHubWrite bool   `json:"-"`
	Kind             string `json:"kind"` // "machine", "agent", or "mod"
	Machine          string `json:"machine,omitempty"`
	Agent            string `json:"agent,omitempty"`
	Mod              string `json:"mod,omitempty"`
}

// Grant is what a running mod's token allows.
type Grant struct {
	OriginHost    string
	OriginMachine string
	Org           string
	Mod           string
	Can           map[string]bool
	Depth         int
}

type token struct {
	Grant
	expires time.Time
}

// Service deploys, lists, and runs an org's mods.
type Service struct {
	store *Store
	rt    *Runtime
	log   *slog.Logger
	// APIBase is the URL mods use to call back into this server, e.g. http://127.0.0.1:8080.
	APIBase string
	// Timeout bounds one call (default 15 minutes).
	Timeout time.Duration

	mu     sync.Mutex
	tokens map[string]token
}

// NewService runs mods from store with rt.
func NewService(store *Store, rt *Runtime, apiBase string, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{store: store, rt: rt, log: log, APIBase: apiBase, Timeout: 15 * time.Minute, tokens: map[string]token{}}
}

// Error is a failure with a code the API returns as is.
type Error struct{ Code, Message string }

func (e *Error) Error() string { return e.Message }

func errf(code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// check validates a mod's metadata.
func check(m Meta) error {
	if !ValidName(m.Name) {
		return errf("bad_request", "mod name %q: use lowercase letters, digits, and dashes, starting with a letter", m.Name)
	}
	if slices.Contains(Reserved, m.Name) {
		return errf("bad_request", "a mod can't be called %s: `cdrop %s` starts that agent. Give it another name.", m.Name, m.Name)
	}
	for _, c := range m.Can {
		known := false
		for _, k := range capabilities {
			known = known || c == k
		}
		if !known {
			return errf("bad_request", "unknown capability %q (use %s)", c, strings.Join(capabilities, ", "))
		}
	}
	return nil
}

// Describe checks a mod's source and returns what it says about itself.
func (s *Service) Describe(ctx context.Context, source string) (Meta, error) {
	if len(source) > 1<<20 {
		return Meta{}, errf("bad_request", "a mod is one file of at most 1 MB")
	}
	meta, err := s.rt.Describe(ctx, source)
	if err != nil {
		return Meta{}, errf("bad_request", "%v", err)
	}
	return meta, check(meta)
}

// Deploy makes source, which Describe said is meta, the org's mod of that name, replacing any earlier one.
func (s *Service) Deploy(org, author, source string, meta Meta) (Summary, error) {
	m, err := s.store.Put(org, meta, source, author)
	if err != nil {
		return Summary{}, err
	}
	s.log.Info("mod deployed", "org", org, "mod", meta.Name, "author", author)
	return summaryOf(&m), nil
}

// Get returns a deployed mod, or an error that says there is none.
func (s *Service) Get(org, name string) (*Mod, string, error) {
	m, src, err := s.store.Get(org, name)
	if errors.Is(err, ErrNotFound) {
		return nil, "", errf("not_found", "there is no mod %s", name)
	}
	return m, src, err
}

// History is one mod with every source it has run: what a page shows to say what changed.
type History struct {
	Detail
	Versions []Version `json:"versions"`
}

// History returns a mod with its past sources, newest first. A mod deployed before sources were kept
// has only its current one.
func (s *Service) History(org, name string) (History, error) {
	m, src, err := s.Get(org, name)
	if err != nil {
		return History{}, err
	}
	usage, err := s.store.Usage(org)
	if err != nil {
		return History{}, err
	}
	versions, err := s.store.Versions(org, name, 50)
	if err != nil {
		return History{}, err
	}
	if len(versions) == 0 {
		versions = []Version{{Author: m.Author, Deployed: m.Deployed, Source: src}}
	}
	return History{Detail: Detail{Summary: summaryOf(m), Source: src, Usage: usage[name]}, Versions: versions}, nil
}

// Remove deletes the org's mod of that name and its key-value data.
func (s *Service) Remove(org, name string) error {
	if err := s.store.Delete(org, name); err != nil {
		if errors.Is(err, ErrNotFound) {
			return errf("not_found", "there is no mod %s", name)
		}
		return err
	}
	s.log.Info("mod removed", "org", org, "mod", name)
	return nil
}

// Summary is one row of `cdrop mods`.
type Summary struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Can         []string        `json:"can"`
	Input       json.RawMessage `json:"input"`
	Author      string          `json:"author"`
	Deployed    time.Time       `json:"deployed"`
}

// Detail is a mod with its source, for the owners who approve what runs.
type Detail struct {
	Summary
	Source string `json:"source"`
	Usage
}

// Details returns the org's mods with their source.
func (s *Service) Details(org string) ([]Detail, error) {
	mods, err := s.store.List(org)
	if err != nil {
		return nil, err
	}
	usage, err := s.store.Usage(org)
	if err != nil {
		return nil, err
	}
	out := []Detail{}
	for _, m := range mods {
		_, src, err := s.store.Get(org, m.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, Detail{Summary: summaryOf(m), Source: src, Usage: usage[m.Name]})
	}
	return out, nil
}

func summaryOf(m *Mod) Summary {
	return Summary{Name: m.Name, Description: m.Description, Can: m.Can, Input: m.Input, Author: m.Author, Deployed: m.Deployed}
}

// DeleteOrg removes an org's mods and what they stored, in the transaction that deletes the org.
func (s *Service) DeleteOrg(tx *db.Tx, org string) error { return s.store.DeleteOrg(tx, org) }

// List returns the org's mods.
func (s *Service) List(org string) ([]Summary, error) {
	mods, err := s.store.List(org)
	if err != nil {
		return nil, err
	}
	out := []Summary{}
	for _, m := range mods {
		out = append(out, summaryOf(m))
	}
	return out, nil
}

// Grant returns what a mod token allows, if it is live.
func (s *Service) Grant(tok string) (Grant, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[tok]
	if !ok || time.Now().After(t.expires) {
		delete(s.tokens, tok)
		return Grant{}, false
	}
	return t.Grant, true
}

func newToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "cdx_" + hex.EncodeToString(b)
}

// Call runs a mod. depth counts nested mod-to-mod calls.
func (s *Service) Call(ctx context.Context, org, name string, input json.RawMessage, caller Caller, depth int) (json.RawMessage, error) {
	if depth > 4 {
		return nil, errf("bad_request", "mods called each other more than 4 deep")
	}
	m, src, err := s.store.Get(org, name)
	if errors.Is(err, ErrNotFound) {
		return nil, errf("not_found", "org %s has no mod %q", org, name)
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
	tok := newToken()
	s.mu.Lock()
	s.tokens[tok] = token{Grant: Grant{OriginHost: caller.OriginHost, OriginMachine: caller.OriginMachine, Org: org, Mod: name, Can: can, Depth: depth}, expires: time.Now().Add(s.Timeout + time.Minute)}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.tokens, tok)
		s.mu.Unlock()
	}()
	if len(input) == 0 {
		input = json.RawMessage("{}")
	}
	api, _ := url.Parse(s.APIBase)
	out, err := s.rt.exec(ctx, src, invocation{Mode: "run", Input: input, Caller: caller,
		API: &API{Base: s.APIBase, Org: org, Token: tok}}, api.Host, s.Timeout)
	// Every run counts, however it ends; a count that cannot be kept never fails the call.
	if cerr := s.store.Count(org, name, err != nil); cerr != nil {
		s.log.Warn("counting a mod call", "org", org, "mod", name, "err", cerr)
	}
	var modErr *ErrMod
	if errors.As(err, &modErr) {
		return nil, errf("mod_failed", "%s: %s", name, modErr.Message)
	}
	return out, err
}

// KV runs a key-value operation for the mod a token belongs to.
func (s *Service) KV(g Grant, op, key string, value, expected json.RawMessage) (json.RawMessage, bool, error) {
	return s.store.KV(g.Org, g.Mod, op, key, value, expected)
}
