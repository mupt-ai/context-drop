package orgserver

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"contextdrop.dev/context-drop/extension"
	"contextdrop.dev/context-drop/internal/pool"
)

// SetSealKey sets the key extensions' tokens are sealed with at rest. Without one, no extension can
// store a token.
func (s *Store) SetSealKey(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == "" {
		s.sealKey = nil
		return
	}
	sum := sha256.Sum256([]byte(key))
	s.sealKey = sum[:]
}

func (s *Store) gcm() (cipher.AEAD, error) {
	s.mu.Lock()
	key := s.sealKey
	s.mu.Unlock()
	if key == nil {
		return nil, errors.New("no token key is configured (CONTEXT_DROP_TOKEN_KEY)")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts a secret for storage.
func (s *Store) Seal(plain string) (string, error) {
	gcm, err := s.gcm()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), nil)), nil
}

// Unseal decrypts a secret Seal made.
func (s *Store) Unseal(sealed string) (string, error) {
	gcm, err := s.gcm()
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("sealed token is too short")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", errors.New("cannot unseal a stored token; was the token key changed?")
	}
	return string(plain), nil
}

// host is what the server gives an extension, ext.
type host struct {
	s   *Server
	ext string
}

func (h host) Authed(fn func(http.ResponseWriter, *http.Request, extension.Caller)) http.HandlerFunc {
	return h.s.authed(func(w http.ResponseWriter, r *http.Request, c caller) { fn(w, r, c.ext()) })
}

func (h host) Web(fn func(http.ResponseWriter, *http.Request, extension.WebCaller)) http.HandlerFunc {
	return h.s.webAPI(signedIn, func(w http.ResponseWriter, r *http.Request, c webCaller) {
		org, role, ok := h.s.webOrg(w, r, c)
		if !ok {
			return
		}
		out := extension.WebCaller{Org: org, Machine: c.machine, Owner: role == roleOwner}
		if c.user != nil {
			out.UserID, out.Name = c.user.ID, c.user.Name
		}
		fn(w, r, out)
	})
}

func (h host) Approved(w http.ResponseWriter, r *http.Request, c extension.Caller, action, what string) bool {
	return h.s.approved(w, r, c.Org, c.Machine, change{action: action, binding: hash(what)})
}

func (h host) Deliver(ctx context.Context, org, agent, text, from string) *pool.Error {
	_, perr := h.deliver(ctx, org, agent, text, from, nil)
	return perr
}

func (h host) DeliverWatched(ctx context.Context, org, agent, text, from string, w extension.Watch, files ...pool.Attachment) *pool.Error {
	res, perr := h.deliver(ctx, org, agent, text, from, files)
	if perr == nil {
		h.s.watch(org, agent, text, res, h.ext, w, "")
	}
	return perr
}

func (h host) deliver(ctx context.Context, org, agent, text, from string, files []pool.Attachment) (pool.SendResult, *pool.Error) {
	// One that is gone is not_found, which ends what was routed to it.
	agent, machine, session, err := h.s.resolveAgent(org, agent)
	if err != nil {
		return pool.SendResult{}, pool.AsError(err)
	}
	// Files are this extension's to name: another's would be fetched by the wrong one.
	for i := range files {
		files[i].Source = h.ext
	}
	// A person, not a machine, sent it: only a machine that accepts the whole org takes it. Who they are, when
	// the extension knows, goes to a persistent agent, to bind to the turn the message starts.
	origin := &pool.Origin{}
	if pool.IsAgentMachine(machine) {
		origin.Requester = extension.RequesterOf(ctx)
	}
	raw, perr := h.s.call(ctx, org, machine, "send", pool.LocalSend{ID: session, Text: text, From: from, Origin: origin, Attachments: files})
	h.s.recordMessage(nil, org, from, agent, "reply", perr)
	var res pool.SendResult
	if perr == nil {
		_ = json.Unmarshal(raw, &res)
	}
	return res, perr
}

func (h host) Attachment(ctx context.Context, org, agent string, a pool.Attachment) (extension.File, error) {
	for _, e := range h.s.Extensions {
		if at, ok := e.(extension.Attacher); ok && e.Name() == a.Source {
			return at.Attachment(ctx, org, agent, a)
		}
	}
	return extension.File{}, errors.New("nothing here can open it")
}

func (h host) Ask(ctx context.Context, org, agent, question, from string) (string, *pool.Error) {
	agent, machine, session, err := h.s.resolveAgent(org, agent)
	if err != nil {
		return "", pool.AsError(err)
	}
	// As with Deliver, a person asked: only a machine that accepts the whole org answers.
	out, perr := h.s.callFor(ctx, pool.AskWait, org, machine, "ask", pool.LocalAsk{ID: session, Question: question, From: from, Origin: &pool.Origin{}})
	h.s.recordMessage(nil, org, from, agent, "ask", perr)
	if perr != nil {
		return "", perr
	}
	var res pool.AskResult
	if err := json.Unmarshal(out, &res); err != nil {
		return "", pool.Errorf("internal", "%v", err)
	}
	return res.Answer, nil
}

func (h host) AgentName(org, agent string) string { return h.s.agentName(org, agent) }

func (h host) MachinePhoto(org, machine string) string {
	return h.s.publicMachinePhoto(org, machine)
}

func (h host) Connection(r *http.Request, org, by, name, workspace string, connected bool) {
	e := Event{Event: evDisconnected, Actor: by, Target: name}
	if connected {
		e.Event, e.Detail = evConnected, workspace
	}
	h.s.record(r, org, e)
}

func (h host) Changed(r *http.Request, org, by, what string) {
	h.s.record(r, org, Event{Event: evChanged, Actor: by, Target: what})
}

func (h host) Sources(ctx context.Context, org, agent string) []extension.AgentSource {
	out := []extension.AgentSource{}
	for _, e := range h.s.Extensions {
		if src, ok := e.(extension.Source); ok {
			at := src.Apps(ctx, org, agent)
			at.Kind = e.Name()
			if at.Apps == nil {
				at.Apps = []extension.App{}
			}
			out = append(out, at)
		}
	}
	return out
}

// source is the extension named kind that persistent agents hear people through, or the first
// registered Source when kind is empty.
func (h host) source(kind string) (extension.Source, error) {
	for _, e := range h.s.Extensions {
		if x, ok := e.(extension.ExplicitSource); kind == "" && ok && x.ExplicitOnly() {
			continue
		}
		if src, ok := e.(extension.Source); ok && (kind == "" || e.Name() == kind) {
			return src, nil
		}
	}
	if kind == "" {
		return nil, errors.New("this server has no messaging source extension")
	}
	return nil, fmt.Errorf("this server reaches nobody on %s", kind)
}

func (h host) AddApp(ctx context.Context, kind, org, by, agent, name string) (extension.App, error) {
	src, err := h.source(kind)
	if err != nil {
		return extension.App{}, err
	}
	return src.AddApp(ctx, org, by, agent, name)
}

func (h host) RemoveApp(ctx context.Context, kind, org, agent, name string) error {
	src, err := h.source(kind)
	if err != nil {
		return err
	}
	return src.RemoveApp(ctx, org, agent, name)
}

func (h host) RemoveApps(ctx context.Context, org, agent string) error {
	var errs []error
	for _, e := range h.s.Extensions {
		if src, ok := e.(extension.Source); ok {
			errs = append(errs, src.RemoveApps(ctx, org, agent))
		}
	}
	return errors.Join(errs...)
}

func (h host) Places(ctx context.Context, kind, org string, names []string) ([]string, error) {
	src, err := h.source(kind)
	if err != nil {
		return nil, err
	}
	return src.Places(ctx, org, names)
}

func (h host) repoProvider() extension.RepoProvider {
	for _, e := range h.s.Extensions {
		if rp, ok := e.(extension.RepoProvider); ok {
			return rp
		}
	}
	return nil
}

func (h host) AgentRepoScope(org, machine, hostFP, directTool string) ([]string, error) {
	for _, e := range h.s.Extensions {
		if rs, ok := e.(extension.RepoScoper); ok {
			return rs.AgentRepoScope(org, machine, hostFP, directTool)
		}
	}
	return nil, pool.Errorf("forbidden", "no repository grant")
}

func (h host) RepoConnected(org string) (bool, bool) {
	if rp := h.repoProvider(); rp != nil {
		return rp.Connected(org)
	}
	return false, false
}

func (h host) RepoClone(ctx context.Context, org, agent string, scope []string) ([]extension.RepoClone, error) {
	if rp := h.repoProvider(); rp != nil {
		return rp.Clone(ctx, org, agent, scope)
	}
	return nil, nil
}

func (h host) ForgetRepoAgent(org, agent string) {
	if rp := h.repoProvider(); rp != nil {
		rp.ForgetAgent(org, agent)
	}
}

var defaultRepoNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

func (h host) NormalizeRepo(raw string) (string, error) {
	if rp := h.repoProvider(); rp != nil {
		return rp.NormalizeRepo(raw)
	}
	n := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), ".git"))
	if !defaultRepoNameRE.MatchString(n) || strings.Contains(n, "..") {
		return "", fmt.Errorf("use owner/repo, got %q", raw)
	}
	return n, nil
}

func (h host) ExtensionTools(ctx context.Context, org string, audience extension.ToolAudience) []extension.RegisteredTool {
	h.s.syncOrgExtensions(org)
	var out []extension.RegisteredTool
	for _, b := range h.s.registry().All(org) {
		m := b.Manifest()
		sum, hasSummary := b.Summary(ctx, org)
		connected := !hasSummary || sum.Connected
		for _, t := range m.Tools {
			if audience != "" && !t.HasAudience(audience) {
				continue
			}
			out = append(out, extension.RegisteredTool{
				Extension: m.Name,
				Connected: connected,
				Tool:      t,
			})
		}
	}
	return out
}

func (h host) CallExtensionTool(ctx context.Context, org string, c extension.Caller, tool string, args json.RawMessage) (string, error) {
	return h.s.callExtensionTool(ctx, org, c, tool, args)
}

func (h host) HasOrg(org string) bool  { return h.s.store.HasOrg(org) }
func (h host) Style(org string) string { return h.s.store.Style(org) }
func (h host) Each(name string, fn func(string, json.RawMessage) error) error {
	return h.s.store.EachExtension(name, fn)
}
func (h host) Get(name, org string, v any) (bool, error) { return h.s.store.GetExtension(name, org, v) }
func (h host) Update(ctx context.Context, name, org string, v any, fn func() error) error {
	return h.s.store.UpdateExtension(ctx, name, org, v, fn)
}
func (h host) Claim(name, key, org string) error {
	if err := h.s.store.ClaimKey(name, key, org); errors.Is(err, ErrTaken) {
		return extension.ErrTaken
	} else {
		return err
	}
}
func (h host) Append(name, org string, e extension.Entry) error {
	if err := h.s.store.AppendLog(name, org, e); errors.Is(err, ErrWritten) {
		return extension.ErrWritten
	} else {
		return err
	}
}
func (h host) Entries(name, org string, from int64) ([]extension.Entry, error) {
	return h.s.store.LogEntries(name, org, from)
}
func (h host) Head(name, org string) (int64, error)         { return h.s.store.LogHead(name, org) }
func (h host) Trim(name, org string, before int64) error    { return h.s.store.TrimLog(name, org, before) }
func (h host) Release(name, key, org string) error          { return h.s.store.ReleaseKey(name, key, org) }
func (h host) Owner(name, key string) (string, bool, error) { return h.s.store.KeyOwner(name, key) }
func (h host) Once(name, id string) bool                    { return h.s.store.Once(name, id) }
func (h host) Seal(plain string) (string, error)            { return h.s.store.Seal(plain) }
func (h host) Unseal(sealed string) (string, error)         { return h.s.store.Unseal(sealed) }
func (h host) PublicURL() string                            { return h.s.PublicURL }
func (h host) Log() *slog.Logger                            { return h.s.log }

func (h host) HandOff(w http.ResponseWriter, r *http.Request) bool { return h.s.handOff(w, r) }

// ext is the caller as extensions see it.
func (c caller) ext() extension.Caller {
	if c.mod != nil {
		ext := extension.NewCaller(c.org, "", c.mod.Mod, c.mod.Can)
		ext.OriginHost = c.mod.OriginHost
		ext.OriginMachine = c.mod.OriginMachine
		return ext
	}
	ext := extension.NewCaller(c.org, c.machine, "", nil)
	ext.OriginHost = c.host
	return ext
}

// extension returns the extension that owns a send target.
func (s *Server) extension(target string) extension.Extension {
	for _, e := range s.Extensions {
		if e.Owns(target) {
			return e
		}
	}
	return nil
}

func (h host) AgentIdentity(org, machine string) (string, string, error) {
	for _, e := range h.s.Extensions {
		if src, ok := e.(extension.AgentIdentities); ok {
			agent, owner, err := src.AgentIdentity(org, machine)
			if err != nil {
				return "", "", err
			}
			if owner != "" && h.s.store.Role(org, owner) == "" {
				return "", "", errors.New("agent owner is no longer a member")
			}
			if agent != "" {
				return agent, owner, nil
			}
		}
	}
	return "", "", nil
}
