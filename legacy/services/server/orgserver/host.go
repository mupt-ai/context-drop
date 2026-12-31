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
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/services/server/corehost"
	"contextdrop.dev/context-drop/legacy/services/server/db"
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

func (h host) Authed(fn func(http.ResponseWriter, *http.Request, sdk.Caller)) http.HandlerFunc {
	return h.s.authed(func(w http.ResponseWriter, r *http.Request, c caller) { fn(w, r, c.ext()) })
}

func (h host) Web(fn func(http.ResponseWriter, *http.Request, sdk.WebCaller)) http.HandlerFunc {
	return h.s.webAPI(signedIn, func(w http.ResponseWriter, r *http.Request, c webCaller) {
		org, role, ok := h.s.webOrg(w, r, c)
		if !ok {
			return
		}
		out := sdk.WebCaller{Org: org, Machine: c.machine, Owner: role == roleOwner}
		if c.user != nil {
			out.UserID, out.Name = c.user.ID, c.user.Name
		}
		fn(w, r, out)
	})
}

func (h host) Approved(w http.ResponseWriter, r *http.Request, c sdk.Caller, action, what string) bool {
	ch := change{action: action, binding: hash(what)}
	if strings.HasSuffix(action, ".access") {
		ch.subject = what // who reaches agents is the owner's to read, not only to be asked about
	}
	return h.s.approved(w, r, c.Org, c.Machine, ch)
}

func (h host) Deliver(ctx context.Context, org, agent, text, from string) *agentapi.Error {
	return h.DeliverWatched(ctx, org, agent, text, from, sdk.Watch{})
}

type outsidePost struct{}

// DeliverWatched implements sdk.Host. Who it is from is the server's to say, whatever the extension calls them:
// a person's own words are the ones that came from the console, or from an account they linked.
func (h host) DeliverWatched(ctx context.Context, org, agent, text, from string, w sdk.Watch, files ...agentapi.Attachment) *agentapi.Error {
	// One that is gone is not_found, which ends what was routed to it.
	agent, machine, session, err := h.s.resolveAgent(org, agent)
	if err != nil {
		return agentapi.AsError(err)
	}
	// Files are this extension's to name: another's would be fetched by the wrong one.
	for i := range files {
		files[i].Source = h.ext
	}
	who := sdk.RequesterOf(ctx)
	since, human := ctx.Value(corehost.ConsoleMembership{}).(string)
	if !human && who != "" {
		human = h.s.store.linkedBy(org, who, h.ext)
	}
	// No machine sent it, so only a machine that accepts the whole org takes it. Who it is from, when the
	// extension knows, goes to a hire, to bind to the turn the message starts.
	trigger, _ := ctx.Value(triggerKey{}).(triggerDelivery)
	// What a hire or an agent posted is the org's own, but not when it comes with someone's question that it answers.
	_, asked := sdk.MessageDetailsOf(ctx)
	origin := &agentapi.Origin{Human: human, Org: sdk.Relayed(ctx) && ctx.Value(outsidePost{}) == nil && !asked && sdk.SenderOf(ctx) == "", Trigger: trigger.read, TriggerFilter: trigger.filter}
	if agentapi.IsAgentMachine(machine) {
		if d, ok := sdk.MessageDetailsOf(ctx); ok {
			d.Source = h.ext
			origin.Direct = human && who != "" && d.DirectAccount != "" && h.LinkedPerson(org, d.DirectAccount) == who
			origin.Message = &d
		} else if human && since != "" && who != "" {
			origin.Direct = true
			origin.Message = &sdk.MessageDetails{Source: "web", Channel: agent, Sender: who, ReplyTo: "console"}
		} else if human {
			origin.Message = &sdk.MessageDetails{Source: h.ext, Sender: who, ID: sdk.MessageOf(ctx)}
		}
	}
	if id := sdk.SenderOf(ctx); id != "" && agentapi.IsAgentMachine(machine) {
		origin.Sender = "extension/" + h.ext + "/" + id
	}
	if who != "" && agentapi.IsAgentMachine(machine) {
		if since == "" {
			if _, since, _, err = h.Member(org, who); err != nil {
				return agentapi.Errorf("unavailable", "the server could not check who this is from; try again")
			}
		}
		origin.Requester, origin.MemberSince = who, since
	}
	res := h.s.handOver(ctx, org, machine, agentapi.LocalSend{ID: session, Text: text, From: from, Origin: origin, Attachments: files})
	h.s.recordMessage(nil, org, from, agent, "reply", res.Error)
	if res.Error == nil {
		// A person's, when the extension says who they are in the org; else nobody can say whose.
		h.s.trackSent(ctx, sentMessage{org: org, from: partyHuman, person: who, to: partyAgent, via: h.s.via(h.ext), reached: 1})
	}
	ext := h.ext
	if w == (sdk.Watch{}) {
		ext = "" // nothing to tell it of
	}
	describe := h.s.members(org)
	m := Message{Kind: kindSend, To: describe(agent), Text: cmp.Or(sdk.WordsOf(ctx), text), Human: human}
	if human {
		m.From = describe(who)
	}
	h.s.keepSent(org, m, text, res, ext, w)
	return res.Error
}

// KeepWords implements corehost.CoreHost.
func (h host) KeepWords(org, userID, agent, text string) {
	describe := h.s.members(org)
	h.s.keepSent(org, Message{Kind: kindSend, From: describe(userID), To: describe(agent), Text: text, Human: true}, text, agentapi.SendResult{Delivered: true}, "", sdk.Watch{})
}

func (h host) Attachment(ctx context.Context, org, agent string, a agentapi.Attachment) (sdk.File, error) {
	if a.Source == "website" && h.ext == "agents" {
		return h.s.webAttachment(org, agent, a)
	}
	for _, e := range h.s.Extensions {
		if at, ok := e.(sdk.Attacher); ok && e.Name() == a.Source {
			return at.Attachment(ctx, org, agent, a)
		}
	}
	return sdk.File{}, errors.New("nothing here can open it")
}

func (h host) Ask(ctx context.Context, org, agent, question, from string) (string, *agentapi.Error) {
	agent, machine, session, err := h.s.resolveAgent(org, agent)
	if err != nil {
		return "", agentapi.AsError(err)
	}
	// As with Deliver, no machine asked: only a machine that accepts the whole org answers.
	who := sdk.RequesterOf(ctx)
	human := who != "" && h.s.store.linkedBy(org, who, h.ext)
	m := Message{To: h.s.members(org)(agent), Text: cmp.Or(sdk.WordsOf(ctx), question), Human: human}
	if human {
		m.From = h.s.members(org)(who)
	}
	answer, perr := h.s.ask(ctx, org, machine, m, agentapi.LocalAsk{ID: session, Question: question, From: from, Origin: &agentapi.Origin{Human: human}})
	h.s.recordMessage(nil, org, from, agent, "ask", perr)
	return answer, perr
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

func (h host) Sources(ctx context.Context, org, agent string) []sdk.AgentSource {
	out := []sdk.AgentSource{}
	for _, e := range h.s.Extensions {
		if src, ok := e.(sdk.Source); ok {
			at := src.Apps(ctx, org, agent)
			at.Kind = e.Name()
			_, at.CanSetIcon = e.(sdk.Iconer)
			_, at.CanUsePhoto = e.(sdk.AgentIconer)
			if at.Title == "" {
				at.Title = at.Kind
			}
			if at.Apps == nil {
				at.Apps = []sdk.App{}
			}
			out = append(out, at)
		}
	}
	return out
}

type messagingSource interface {
	sdk.Extension
	sdk.Source
}

// source selects an explicitly named source, or the only source if the caller omitted it.
func (h host) source(kind string) (messagingSource, error) {
	var found messagingSource
	for _, e := range h.s.Extensions {
		if src, ok := e.(messagingSource); ok && (kind == "" || e.Name() == kind) {
			if found != nil {
				return nil, errors.New("multiple messaging sources: specify the extension")
			}
			found = src
		}
	}
	if found != nil {
		return found, nil
	}
	if kind == "" {
		return nil, sdk.Errorf("no_source", "this server has no messaging source extension")
	}
	return nil, fmt.Errorf("this server reaches nobody on %s", kind)
}

func (h host) AddApp(ctx context.Context, kind, org, by, agent, name string) (sdk.App, error) {
	src, err := h.source(kind)
	if err != nil {
		return sdk.App{}, err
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
		if src, ok := e.(sdk.Source); ok {
			errs = append(errs, src.RemoveApps(ctx, org, agent))
		}
	}
	return errors.Join(errs...)
}

func (h host) RenameApps(ctx context.Context, org, agent string, from []string, to string) error {
	var errs []error
	for _, e := range h.s.Extensions {
		if r, ok := e.(sdk.AppRenamer); ok {
			errs = append(errs, r.RenameApps(ctx, org, agent, from, to))
		}
	}
	return errors.Join(errs...)
}

// placeKey keeps grants and reply permissions for identical IDs on different
// services separate. Only a compiled source can recognize its own old IDs.
func (h host) placeKey(kind, id string) string {
	if id == "" {
		return ""
	}
	for _, e := range h.s.Extensions {
		if old, ok := e.(sdk.LegacyPlaces); ok && e.Name() == kind && old.LegacyPlaceID(id) {
			return id
		}
	}
	return kind + ":" + id
}

func (h host) Places(ctx context.Context, kind, org string, names []string) ([]string, error) {
	if kind != "" {
		src, err := h.source(kind)
		if err != nil {
			return nil, err
		}
		return src.Places(ctx, org, names)
	}
	// Hire settings may include destinations from different sources. A bare name
	// is unambiguous only when the server has a single messaging source.
	var ids []string
	bindings := h.s.registry().All(org)
	for _, name := range names {
		var owner string
		for _, b := range bindings {
			e := b.InProcess()
			legacy, _ := e.(sdk.LegacyPlaces)
			if _, ok := e.(sdk.Source); ok && (b.Owns(name) || legacy != nil && legacy.LegacyPlaceID(name)) {
				if owner != "" {
					return nil, fmt.Errorf("multiple messaging sources claim %q", name)
				}
				owner = e.Name()
			}
		}
		src, err := h.source(owner)
		if err != nil {
			return nil, err
		}
		resolved, err := src.Places(ctx, org, []string{name})
		if err != nil {
			return nil, err
		}
		if len(resolved) != 1 || resolved[0] == "" {
			return nil, fmt.Errorf("could not resolve %q to one channel", name)
		}
		ids = append(ids, h.placeKey(src.Name(), resolved[0]))
	}
	return ids, nil
}

type repoExtension interface {
	sdk.Extension
	sdk.RepoProvider
}

func (h host) repoProvider() repoExtension {
	for _, e := range h.s.Extensions {
		if rp, ok := e.(repoExtension); ok {
			return rp
		}
	}
	return nil
}

func (h host) AgentRepoScope(org, machine, hostFP, directTool string) ([]string, error) {
	for _, e := range h.s.Extensions {
		if rs, ok := e.(sdk.RepoScoper); ok {
			return rs.AgentRepoScope(org, machine, hostFP, directTool)
		}
	}
	return nil, agentapi.Errorf("forbidden", "no repository grant")
}

func (h host) RepoConnected(org string) (bool, bool) {
	if rp := h.repoProvider(); rp != nil {
		return rp.Connected(org)
	}
	return false, false
}

func (h host) RepoSetup(ctx context.Context, org, agent string, scope []string) ([]sdk.Setup, error) {
	if rp := h.repoProvider(); rp != nil {
		return rp.Setup(ctx, org, agent, scope)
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

func (h host) ExtensionTools(ctx context.Context, org string, audience sdk.ToolAudience) []sdk.RegisteredTool {
	h.s.syncOrgExtensions(org)
	var out []sdk.RegisteredTool
	for _, b := range h.s.registry().All(org) {
		m := b.Manifest()
		sum, hasSummary := b.Summary(ctx, org)
		connected := !hasSummary || sum.Connected
		for _, t := range m.Tools {
			if audience != "" && !t.HasAudience(audience) {
				continue
			}
			out = append(out, sdk.RegisteredTool{
				Extension: m.Name,
				Connected: connected,
				Tool:      t,
			})
		}
	}
	return out
}

func (h host) CallExtensionTool(ctx context.Context, org string, c sdk.Caller, tool string, args json.RawMessage) (string, error) {
	return h.s.callExtensionTool(ctx, org, c, tool, args)
}

func (h host) HasOrg(org string) bool { return h.s.store.HasOrg(org) }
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

// held is the transaction in which a server changes the state of a machine it hosts (corehost.Held). Everything here
// goes through tx: a separate query would deadlock on SQLite's single connection.
type held struct {
	tx  *db.Tx
	org string
}

func (h held) ReadWeb(agent, message string) error {
	_, err := h.tx.Exec(`UPDATE messages SET receipt = ?, read_at = ?
        WHERE org = ? AND id = ? AND recipient = ? AND read_at = 0
        AND id IN (SELECT message_id FROM web_messages WHERE org = ?)`, receiptRead, time.Now().UnixMilli(), h.org, message, agent, h.org)
	return err
}

func (h held) Current(userID, since, keyID string) (bool, error) {
	now, err := speaksSince(h.tx, h.org, userID, keyID, h.tx.ForUpdate())
	return now != "" && now == since, err
}

func (h held) Answer(agent, name, keyID string, at agentapi.App, a corehost.Answer) error {
	m := Message{Kind: kindDone, From: Member{ID: agent, Name: name, Kind: agentapi.Pi}, To: Member{ID: keyID, Kind: kindApp}, ReplyTo: at.Message, Thread: at.Thread}
	if !a.Done {
		if perr := checkText(a.Text); perr != nil {
			return perr
		}
		m.Kind, m.Text = kindSend, a.Text
	} else if a.Error != "" {
		m.Error = agentapi.Errorf("failed", "%s", a.Error)
	}
	err := h.tx.QueryRow(`SELECT label FROM keys WHERE org = ? AND id = ? AND only_hire = ?`+h.tx.ForUpdate(), h.org, keyID, agent).Scan(&m.To.Name)
	if db.NoRows(err) {
		return corehost.ErrKeyRevoked
	}
	if err == nil {
		_, err = insertMessage(h.tx, h.org, m, keyID, "")
	}
	return err
}

// checkHosting fails with ErrHeld unless lease still holds the machine, and locks it until tx ends.
func checkHosting(tx *db.Tx, org, machine, lease string) error {
	var current string
	err := tx.QueryRow(`SELECT conn FROM presence WHERE org = ? AND machine = ?`+tx.ForUpdate(), org, machine).Scan(&current)
	if db.NoRows(err) || (err == nil && current != lease) {
		return corehost.ErrHeld
	}
	return err
}

func (h host) UpdateAsHost(ctx context.Context, name, org, machine, credential string, v any, fn func(corehost.Held) error) error {
	who, lease, ok := h.s.hostedCredential(credential)
	if !ok || who.org != org || who.name != machine {
		return corehost.ErrHeld
	}
	return h.s.store.updateExtension(ctx, name, org, v, func(tx *db.Tx) error {
		if err := checkHosting(tx, org, machine, lease); err != nil {
			return err
		}
		return fn(held{tx, org})
	})
}

func (h host) FencedLog(ctx context.Context, name, org, machine, credential string, v any, authorize func(corehost.Held) (string, error), op func(corehost.LockedLog) error) error {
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
		log, err := authorize(held{tx, org})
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

func (l lockedLog) Append(e sdk.Entry) error {
	if err := appendLog(l.tx, l.name, l.org, e); errors.Is(err, ErrWritten) {
		return sdk.ErrWritten
	} else {
		return err
	}
}
func (l lockedLog) Entries(from int64) ([]sdk.Entry, error) {
	return logEntries(l.tx, l.name, l.org, from)
}
func (l lockedLog) Page(from int64, maxBytes, maxEntries int) ([]sdk.Entry, bool, error) {
	return logPage(l.tx, l.pg, l.name, l.org, from, maxBytes, maxEntries)
}

func (h host) Claim(name, key, org string) error {
	if err := h.s.store.ClaimKey(name, key, org); errors.Is(err, ErrTaken) {
		return sdk.ErrTaken
	} else {
		return err
	}
}
func (h host) Append(name, org string, e sdk.Entry) error {
	if err := h.s.store.AppendLog(name, org, e); errors.Is(err, ErrWritten) {
		return sdk.ErrWritten
	} else {
		return err
	}
}
func (h host) Entries(name, org string, from int64) ([]sdk.Entry, error) {
	return h.s.store.LogEntries(name, org, from)
}
func (h host) EntriesPage(name, org string, from int64, maxBytes, maxEntries int) ([]sdk.Entry, bool, error) {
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
func (c caller) ext() sdk.Caller {
	if c.mod != nil {
		ext := sdk.NewCaller(c.org, "", c.mod.Mod, c.mod.Can)
		ext.OriginHost = c.mod.OriginHost
		ext.OriginMachine = c.mod.OriginMachine
		return ext
	}
	ext := sdk.NewCaller(c.org, c.machine, "", nil)
	ext.OriginHost = c.host
	return ext
}
