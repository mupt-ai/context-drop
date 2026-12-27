package orgserver

import (
	"cmp"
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

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/db"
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
func (s *Store) Seal(plain string) (string, error) { return s.seal(plain, nil) }
func (s *Store) seal(plain string, purpose []byte) (string, error) {
	gcm, err := s.gcm()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), purpose)), nil
}

// Unseal decrypts a secret Seal made.
func (s *Store) Unseal(sealed string) (string, error) { return s.unseal(sealed, nil) }
func (s *Store) unseal(sealed string, purpose []byte) (string, error) {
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
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], purpose)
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

func (h host) Authed(fn func(http.ResponseWriter, *http.Request, extensionapi.Caller)) http.HandlerFunc {
	return h.s.authed(func(w http.ResponseWriter, r *http.Request, c caller) { fn(w, r, c.ext()) })
}

func (h host) Web(fn func(http.ResponseWriter, *http.Request, extensionapi.WebCaller)) http.HandlerFunc {
	return h.s.webAPI(signedIn, func(w http.ResponseWriter, r *http.Request, c webCaller) {
		org, role, ok := h.s.webOrg(w, r, c)
		if !ok {
			return
		}
		out := extensionapi.WebCaller{Org: org, Machine: c.machine, Owner: role == roleOwner}
		if c.user != nil {
			out.UserID, out.Name = c.user.ID, c.user.Name
		}
		fn(w, r, out)
	})
}

func (h host) Approved(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, action, what string) bool {
	return h.s.approved(w, r, c.Org, c.Machine, change{action: action, binding: hash(what)})
}

func (h host) Deliver(ctx context.Context, org, agent, text, from string) *pool.Error {
	_, perr := h.deliver(ctx, org, agent, text, from, nil)
	return perr
}

func (h host) DeliverWatched(ctx context.Context, org, agent, text, from string, w extensionapi.Watch, files ...pool.Attachment) *pool.Error {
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
	// the extension knows, goes to a hire, to bind to the turn the message starts.
	origin := &pool.Origin{}
	if pool.IsAgentMachine(machine) {
		origin.Requester = extensionapi.RequesterOf(ctx)
		if id := extensionapi.SenderOf(ctx); id != "" {
			origin.Sender = "extension/" + h.ext + "/" + id
		}
		origin.MemberSince, _ = ctx.Value(corehost.ConsoleMembership{}).(string)
		if origin.Requester != "" && origin.MemberSince == "" {
			_, origin.MemberSince, _, _ = h.Member(org, origin.Requester)
		}
	}
	raw, perr := h.s.call(ctx, org, machine, "send", pool.LocalSend{ID: session, Text: text, From: from, Origin: origin, Attachments: files})
	h.s.recordMessage(nil, org, from, agent, "reply", perr)
	var res pool.SendResult
	if perr == nil {
		_ = json.Unmarshal(raw, &res)
		// A person's, when the extension says who they are in the org; else nobody can say whose.
		h.s.trackSent(ctx, sentMessage{org: org, from: partyHuman, person: extensionapi.RequesterOf(ctx), to: partyAgent, via: h.s.via(h.ext), reached: 1})
	}
	return res, perr
}

func (h host) Attachment(ctx context.Context, org, agent string, a pool.Attachment) (extensionapi.File, error) {
	for _, e := range h.s.Extensions {
		if at, ok := e.(extensionapi.Attacher); ok && e.Name() == a.Source {
			return at.Attachment(ctx, org, agent, a)
		}
	}
	return extensionapi.File{}, errors.New("nothing here can open it")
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

func (h host) Sources(ctx context.Context, org, agent string) []extensionapi.AgentSource {
	out := []extensionapi.AgentSource{}
	for _, e := range h.s.Extensions {
		if src, ok := e.(extensionapi.Source); ok {
			at := src.Apps(ctx, org, agent)
			at.Kind = e.Name()
			if at.Apps == nil {
				at.Apps = []extensionapi.App{}
			}
			out = append(out, at)
		}
	}
	return out
}

// source is the extension named kind that hires hear people through, or the first
// registered Source when kind is empty.
func (h host) source(kind string) (extensionapi.Source, error) {
	for _, e := range h.s.Extensions {
		if src, ok := e.(extensionapi.Source); ok && (kind == "" || e.Name() == kind) {
			return src, nil
		}
	}
	if kind == "" {
		return nil, errors.New("this server has no messaging source extension")
	}
	return nil, fmt.Errorf("this server reaches nobody on %s", kind)
}

func (h host) AddApp(ctx context.Context, kind, org, by, agent, name string) (extensionapi.App, error) {
	src, err := h.source(kind)
	if err != nil {
		return extensionapi.App{}, err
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
		if src, ok := e.(extensionapi.Source); ok {
			errs = append(errs, src.RemoveApps(ctx, org, agent))
		}
	}
	return errors.Join(errs...)
}

func (h host) RenameApps(ctx context.Context, org, agent string, from []string, to string) error {
	var errs []error
	for _, e := range h.s.Extensions {
		if r, ok := e.(extensionapi.AppRenamer); ok {
			errs = append(errs, r.RenameApps(ctx, org, agent, from, to))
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

func (h host) repoProvider() extensionapi.RepoProvider {
	for _, e := range h.s.Extensions {
		if rp, ok := e.(extensionapi.RepoProvider); ok {
			return rp
		}
	}
	return nil
}

func (h host) AgentRepoScope(org, machine, hostFP, directTool string) ([]string, error) {
	for _, e := range h.s.Extensions {
		if rs, ok := e.(extensionapi.RepoScoper); ok {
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

func (h host) RepoClone(ctx context.Context, org, agent string, scope []string) ([]extensionapi.RepoClone, error) {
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

func (h host) ExtensionTools(ctx context.Context, org string, audience extensionapi.ToolAudience) []extensionapi.RegisteredTool {
	h.s.syncOrgExtensions(org)
	var out []extensionapi.RegisteredTool
	for _, b := range h.s.registry().All(org) {
		m := b.Manifest()
		sum, hasSummary := b.Summary(ctx, org)
		connected := !hasSummary || sum.Connected
		for _, t := range m.Tools {
			if audience != "" && !t.HasAudience(audience) {
				continue
			}
			out = append(out, extensionapi.RegisteredTool{
				Extension: m.Name,
				Connected: connected,
				Tool:      t,
			})
		}
	}
	return out
}

func (h host) CallExtensionTool(ctx context.Context, org string, c extensionapi.Caller, tool string, args json.RawMessage) (string, error) {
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
func (h host) UpdateAndSignal(ctx context.Context, name, org string, v any, topic string, fn func() error) error {
	st := h.s.store
	err := st.updateExtension(ctx, name, org, v, func(tx *db.Tx) error {
		if err := fn(); err != nil {
			return err
		}
		if st.db.PG {
			// Postgres delivers NOTIFY only if the surrounding transaction commits.
			_, err := tx.Exec(`SELECT pg_notify(?, ?)`, relayChannel, "signal|"+topic)
			return err
		}
		return nil
	})
	if err == nil && !st.db.PG {
		st.signals.wake(topic)
	}
	return err
}

func (h host) WatchSignal(topic string) (<-chan struct{}, func()) {
	return h.s.store.signals.watch(topic)
}

func checkMembership(tx *db.Tx, org string) corehost.CheckMembership {
	return func(userID, since, keyID string) (bool, error) {
		if keyID != "" {
			var user string
			err := tx.QueryRow(`SELECT user_id FROM api_keys WHERE org = ? AND id = ? AND can IN (?, ?)`+tx.ForUpdate(), org, keyID, canMessage, canStart).Scan(&user)
			if db.NoRows(err) {
				return false, nil
			}
			if err != nil || userID != user {
				return false, err
			}
		}
		var epoch string
		err := tx.QueryRow(`SELECT added_at FROM org_members WHERE org = ? AND user_id = ?`+tx.ForUpdate(), org, userID).Scan(&epoch)
		if db.NoRows(err) {
			return false, nil
		}
		return err == nil && epoch == since, err
	}
}

func checkHosting(tx *db.Tx, org, machine, lease string) error {
	var current string
	err := tx.QueryRow(`SELECT conn FROM presence WHERE org = ? AND machine = ?`+tx.ForUpdate(), org, machine).Scan(&current)
	if db.NoRows(err) || (err == nil && current != lease) {
		return corehost.ErrHeld
	}
	return err
}

func (h host) UpdateAsHost(ctx context.Context, name, org, machine, credential string, v any, fn func() error) error {
	return h.UpdateAsHostWithMembership(ctx, name, org, machine, credential, v, func(corehost.CheckMembership) error { return fn() })
}

func (h host) UpdateAsHostWithMembership(ctx context.Context, name, org, machine, credential string, v any, fn func(corehost.CheckMembership) error) error {
	who, lease, ok := h.s.hostedCredential(credential)
	if !ok || who.org != org || who.name != machine {
		return corehost.ErrHeld
	}
	return h.s.store.updateExtension(ctx, name, org, v, func(tx *db.Tx) error {
		if err := checkHosting(tx, org, machine, lease); err != nil {
			return err
		}
		return fn(checkMembership(tx, org))
	})
}

func (h host) FencedLog(ctx context.Context, name, org, machine, credential string, v any, authorize func(corehost.CheckMembership) (string, error), op func(corehost.LockedLog) error) error {
	who, lease, ok := h.s.hostedCredential(credential)
	if !ok || who.org != org || who.name != machine {
		return corehost.ErrHeld
	}
	st := h.s.store
	return st.db.InTx(ctx, func(tx *db.Tx) error {
		// Same lock order as UpdateAsHost. No state rewrite on a journal page or commit.
		var data string
		err := tx.QueryRow(`SELECT data FROM extension_state WHERE name = ? AND org = ?`+tx.ForUpdate(), name, org).Scan(&data)
		if db.NoRows(err) {
			return corehost.ErrHeld
		}
		if err != nil {
			return err
		}
		if err := checkHosting(tx, org, machine, lease); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(data), v); err != nil {
			return err
		}
		log, err := authorize(checkMembership(tx, org))
		if err != nil {
			return err
		}
		return op(lockedLog{tx, st.db.PG, log, org})
	})
}

type lockedLog struct {
	tx        *db.Tx
	pg        bool
	name, org string
}

func (l lockedLog) Append(e extensionapi.Entry) error {
	if err := appendLog(l.tx, l.name, l.org, e); errors.Is(err, ErrWritten) {
		return extensionapi.ErrWritten
	} else {
		return err
	}
}
func (l lockedLog) Entries(from int64) ([]extensionapi.Entry, error) {
	return logEntries(l.tx, l.name, l.org, from)
}
func (l lockedLog) Page(from int64, maxBytes, maxEntries int) ([]extensionapi.Entry, bool, error) {
	return logPage(l.tx, l.pg, l.name, l.org, from, maxBytes, maxEntries)
}

func (h host) Claim(name, key, org string) error {
	if err := h.s.store.ClaimKey(name, key, org); errors.Is(err, ErrTaken) {
		return extensionapi.ErrTaken
	} else {
		return err
	}
}
func (h host) Append(name, org string, e extensionapi.Entry) error {
	if err := h.s.store.AppendLog(name, org, e); errors.Is(err, ErrWritten) {
		return extensionapi.ErrWritten
	} else {
		return err
	}
}
func (h host) Entries(name, org string, from int64) ([]extensionapi.Entry, error) {
	return h.s.store.LogEntries(name, org, from)
}
func (h host) EntriesPage(name, org string, from int64, maxBytes, maxEntries int) ([]extensionapi.Entry, bool, error) {
	return h.s.store.LogPage(name, org, from, maxBytes, maxEntries)
}
func (h host) Head(name, org string) (int64, error)         { return h.s.store.LogHead(name, org) }
func (h host) Trim(name, org string, before int64) error    { return h.s.store.TrimLog(name, org, before) }
func (h host) Release(name, key, org string) error          { return h.s.store.ReleaseKey(name, key, org) }
func (h host) Owner(name, key string) (string, bool, error) { return h.s.store.KeyOwner(name, key) }
func (h host) Once(name, id string) bool                    { return h.s.store.Once(name, id) }
func (h host) Seal(plain string) (string, error)            { return h.s.store.Seal(plain) }
func (h host) Unseal(sealed string) (string, error)         { return h.s.store.Unseal(sealed) }
func (h host) PublicURL() string                            { return cmp.Or(h.s.CallbackURL, h.s.PublicURL) }
func (h host) Log() *slog.Logger                            { return h.s.log }

func (h host) HandOff(w http.ResponseWriter, r *http.Request) bool { return h.s.handOff(w, r) }

// ext is the caller as extensions see it.
func (c caller) ext() extensionapi.Caller {
	if c.mod != nil {
		ext := extensionapi.NewCaller(c.org, "", c.mod.Mod, c.mod.Can)
		ext.OriginHost = c.mod.OriginHost
		ext.OriginMachine = c.mod.OriginMachine
		return ext
	}
	ext := extensionapi.NewCaller(c.org, c.machine, "", nil)
	ext.OriginHost = c.host
	return ext
}

// extension returns the extension that owns a send target.
func (s *Server) extension(target string) extensionapi.Extension {
	for _, e := range s.Extensions {
		if e.Owns(target) {
			return e
		}
	}
	return nil
}
