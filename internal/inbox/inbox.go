// Package inbox lets a person be reached over the API: one more way a message to them goes, beside the org's
// extensions, for whoever would rather have an app of their own (a terminal app, or a bridge from another
// messaging app) than Slack.
//
// A person makes a key from a machine they added (`cdrop people key create`). While they have one, the API is
// one of the ways the org reaches them, which they can prefer (`cdrop people prefer me api`): a message sent to
// them that way waits in their inbox, which their app reads with the key, and what the app answers comes back
// to the agent that sent the message, as a Slack DM's answer does. A key reads only its person's inbox and
// answers only as them, and only while they are in the org.
//
// It is hosted as an extension, named api, that owns the send targets api:USER-ID; nothing else in the server
// knows of it.
package inbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/pool"
)

// Name is the extension's name, the start of its routes and of its send targets.
const Name = "api"

const (
	// keyPrefix starts every person's key, so it is told from an agent's (cdak_).
	keyPrefix = "cdpk_"
	// maxKeys is how many keys one person has in an org.
	maxKeys = 10
	// maxMessages is how many messages an inbox keeps: older ones are dropped.
	maxMessages = 500
	// maxText is the longest message or answer, in bytes.
	maxText = 16_000
	// maxRead is the most messages one read returns.
	maxRead = 100
	// rateLimit is how many answers one key sends a minute, on each server.
	rateLimit = 60
)

// Target is the send target that reaches a person's inbox.
func Target(userID string) string { return Name + ":" + userID }

// Ext keeps every org's people's keys and inboxes.
type Ext struct {
	host corehost.CoreHost

	rateMu sync.Mutex
	rates  map[string]rate
}

type rate struct {
	start time.Time
	n     int
}

// key is a key one person's app reads their inbox and answers with. Only a hash of its secret is kept.
//
// Since is when the person joined the org, as it was when the key was made: a person who leaves and joins
// again has a new one, so a key from before never works again. Inbox names the inbox the key reads, which
// every live key of the person shares; once they have none, the next key gets a new one, so nothing written to
// the old inbox, before or as it was given up, is read again.
type key struct {
	ID    string    `json:"id"`
	User  string    `json:"user"`
	Label string    `json:"label"`
	Hash  string    `json:"hash"`
	At    time.Time `json:"at"`
	Since string    `json:"since"`
	Inbox string    `json:"inbox"`
}

// state is what the API keys of an org: its people's keys.
type state struct {
	Keys []key `json:"keys,omitempty"`
}

// of is a person's keys from their membership since since; with since empty, all of them.
func (st state) of(user, since string) []key {
	var out []key
	for _, k := range st.Keys {
		if k.User == user && (since == "" || k.Since == since) {
			out = append(out, k)
		}
	}
	return out
}

// live is a person's keys that work now, while they are in the org, and the inbox those keys read.
func (e *Ext) live(org, user string, st state) ([]key, string) {
	_, since, ok, _ := e.host.Member(org, user)
	if !ok {
		return nil, ""
	}
	keys := st.of(user, since)
	if len(keys) == 0 {
		return nil, ""
	}
	return keys, keys[0].Inbox
}

// Message is one message in a person's inbox, as their app reads it.
type Message struct {
	Seq int64  `json:"seq"`
	ID  string `json:"message_id"`
	// From is who sent it, and Agent the agent an answer goes to; empty when nobody waits on one, as for a
	// mod's message.
	From  string    `json:"from"`
	Agent string    `json:"agent,omitempty"`
	Text  string    `json:"text"`
	At    time.Time `json:"at"`
}

// KeyInfo is a key as its person lists it; Key, the secret, is there only when it was just made.
type KeyInfo struct {
	ID    string    `json:"id"`
	Label string    `json:"label"`
	At    time.Time `json:"at"`
	Key   string    `json:"key,omitempty"`
}

func inboxLog(inbox string) string { return Name + "/" + inbox }

func hashOf(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// Name implements extensionapi.Extension.
func (e *Ext) Name() string { return Name }

// Manifest implements extensionapi.Manifested: the API is reached as a person's way, by their ID, so it
// declares no send targets for agents to name.
func (e *Ext) Manifest() extensionapi.Manifest {
	return extensionapi.Manifest{Name: Name, Title: "API", Description: "People read messages for them and answer them from apps of their own."}
}

// Owns implements extensionapi.Extension.
func (e *Ext) Owns(target string) bool {
	user, ok := strings.CutPrefix(target, Name+":")
	return ok && pool.IsPersonID(user)
}

// Register implements extensionapi.Extension.
func (e *Ext) Register(mux *http.ServeMux, h extensionapi.Host) error {
	ch, ok := h.(corehost.CoreHost)
	if !ok {
		return errors.New("the api extension requires CoreHost")
	}
	e.host = ch
	mux.HandleFunc("POST /v1/{org}/api/keys/create", h.Authed(e.handleKeyCreate))
	mux.HandleFunc("POST /v1/{org}/api/keys/list", h.Authed(e.handleKeyList))
	mux.HandleFunc("POST /v1/{org}/api/keys/revoke", h.Authed(e.handleKeyRevoke))
	mux.HandleFunc("GET /v1/{org}/api/messages", e.handleMessages)
	mux.HandleFunc("POST /v1/{org}/api/messages/{id}/reply", e.handleReply)
	return nil
}

// Contacts implements extensionapi.Contacter: the API reaches everyone with a key, under their keys' labels.
func (e *Ext) Contacts(_ context.Context, org string, people []extensionapi.PersonInfo) []extensionapi.Contact {
	if e.host == nil {
		return nil
	}
	var st state
	if _, err := e.host.Get(Name, org, &st); err != nil {
		return nil
	}
	var out []extensionapi.Contact
	for _, p := range people {
		keys, _ := e.live(org, p.UserID, st)
		if len(keys) == 0 {
			continue
		}
		var labels []string
		for _, k := range keys {
			labels = append(labels, k.Label)
		}
		out = append(out, extensionapi.Contact{UserID: p.UserID, Target: Target(p.UserID), Handle: strings.Join(labels, ", "), Linked: true})
	}
	return out
}

// Send implements extensionapi.Extension: the message waits in the person's inbox, for their app.
func (e *Ext) Send(_ context.Context, c extensionapi.Caller, target, text, from, replyTo string) (pool.SendResult, *pool.Error) {
	user := strings.TrimPrefix(target, Name+":")
	name, _, ok, _ := e.host.Member(c.Org, user)
	if !ok {
		return pool.SendResult{}, pool.Errorf("not_found", "nobody in %s has the ID %s", c.Org, user)
	}
	noKey := pool.Errorf("not_found", "%s has no API key, so the API does not reach them", name)
	var st state
	if _, err := e.host.Get(Name, c.Org, &st); err != nil {
		return pool.SendResult{}, pool.Errorf("failed", "%v", err)
	}
	_, inbox := e.live(c.Org, user, st)
	if inbox == "" {
		return pool.SendResult{}, noKey
	}
	if len(text) > maxText {
		return pool.SendResult{}, pool.Errorf("bad_request", "a message over the API is at most %d bytes; send a long one in parts", maxText)
	}
	m := Message{ID: "pm_" + hex.EncodeToString(random(16)), From: from, Agent: replyTo, Text: text, At: time.Now().UTC()}
	if err := e.add(c.Org, inbox, m); err != nil {
		return pool.SendResult{}, pool.Errorf("failed", "%v", err)
	}
	// Their last key revoked while it was written: that inbox is read by no key again, so it did not reach them.
	if _, err := e.host.Get(Name, c.Org, &st); err == nil {
		if _, now := e.live(c.Org, user, st); now != inbox {
			e.drop(c.Org, inbox)
			return pool.SendResult{}, noKey
		}
	}
	return pool.SendResult{ID: target, Delivered: true, Via: "API"}, nil
}

// add puts a message in an inbox, at the place after its last.
func (e *Ext) add(org, inbox string, m Message) error {
	name := inboxLog(inbox)
	for range 10 {
		head, err := e.host.Head(name, org)
		if err != nil {
			return err
		}
		m.Seq = head + 1
		data, _ := json.Marshal(m)
		err = e.host.Append(name, org, extensionapi.Entry{Seq: m.Seq, ID: m.ID, Data: string(data)})
		if errors.Is(err, extensionapi.ErrWritten) {
			continue
		}
		if err != nil {
			return err
		}
		// The message is in: dropping older ones is tidying, which the next message tries again.
		if m.Seq > maxMessages {
			if err := e.host.Trim(name, org, m.Seq-maxMessages+1); err != nil {
				e.host.Log().Warn("api inbox trim", "org", org, "err", err)
			}
		}
		return nil
	}
	return errors.New("the inbox is being written too fast; try again")
}

// drop deletes an inbox no key reads any more. Nothing reads it again, as a key made later reads a new one,
// so this only frees the space.
func (e *Ext) drop(org, inbox string) {
	name := inboxLog(inbox)
	if head, err := e.host.Head(name, org); err == nil {
		_ = e.host.Trim(name, org, head+1)
	}
}

// person is who a machine's call to manage keys is for: the person who added it, and since when they are in
// the org. A mod, and a machine nobody added (a hire's among them), manage nobody's.
func (e *Ext) person(w http.ResponseWriter, c extensionapi.Caller) (user, since string, ok bool) {
	if c.Mod != "" {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "mods cannot manage API keys")
		return "", "", false
	}
	user, _ = e.host.Person(c.Org, c.Machine)
	if user == "" {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "nobody in "+c.Org+" added "+c.Machine+", so it has nobody's API keys")
		return "", "", false
	}
	_, since, ok, _ = e.host.Member(c.Org, user)
	if !ok {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "whoever added "+c.Machine+" is no longer in "+c.Org)
		return "", "", false
	}
	return user, since, true
}

func (e *Ext) handleKeyCreate(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	user, since, ok := e.person(w, c)
	if !ok {
		return
	}
	var in struct {
		Label string `json:"label"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	label := strings.TrimSpace(in.Label)
	if label == "" || len(label) > 64 || !utf8.ValidString(label) || strings.ContainsAny(label, "\n\r\t,") {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "a label is 1 to 64 characters, on one line and with no commas, such as phone")
		return
	}
	id := hex.EncodeToString(random(8))
	secret := base64.RawURLEncoding.EncodeToString(random(32))
	k := key{ID: id, User: user, Label: label, Hash: hashOf(secret), At: time.Now().UTC(), Since: since}
	var st state
	var stale []string
	err := e.host.Update(r.Context(), Name, c.Org, &st, func() error {
		// Keys from before they last joined never work again: they go now.
		stale = nil
		st.Keys = slices.DeleteFunc(st.Keys, func(o key) bool {
			gone := o.User == user && o.Since != since
			if gone && !slices.Contains(stale, o.Inbox) {
				stale = append(stale, o.Inbox)
			}
			return gone
		})
		mine := st.of(user, since)
		k.Inbox = hex.EncodeToString(random(16))
		if len(mine) > 0 {
			k.Inbox = mine[0].Inbox
		}
		switch {
		case len(mine) >= maxKeys:
			return pool.Errorf("bad_request", "you have %d API keys in %s, the most there can be; revoke one first", maxKeys, c.Org)
		case slices.ContainsFunc(mine, func(o key) bool { return strings.EqualFold(o.Label, label) }):
			return pool.Errorf("bad_request", "you have an API key labelled %s; choose another label", label)
		}
		st.Keys = append(st.Keys, k)
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	for _, inbox := range stale {
		e.drop(c.Org, inbox)
	}
	extensionapi.WriteJSON(w, http.StatusOK, KeyInfo{ID: id, Label: label, At: k.At, Key: keyPrefix + id + "_" + secret})
}

func (e *Ext) handleKeyList(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	user, since, ok := e.person(w, c)
	if !ok {
		return
	}
	var st state
	if _, err := e.host.Get(Name, c.Org, &st); err != nil {
		fail(w, err)
		return
	}
	out := []KeyInfo{}
	for _, k := range st.of(user, since) {
		out = append(out, KeyInfo{ID: k.ID, Label: k.Label, At: k.At})
	}
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

func (e *Ext) handleKeyRevoke(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	user, since, ok := e.person(w, c)
	if !ok {
		return
	}
	var in struct {
		Key string `json:"key"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	var st state
	var gone KeyInfo
	var inbox string
	left := 0
	err := e.host.Update(r.Context(), Name, c.Org, &st, func() error {
		i := slices.IndexFunc(st.Keys, func(k key) bool {
			return k.User == user && k.Since == since && (k.ID == in.Key || strings.EqualFold(k.Label, strings.TrimSpace(in.Key)))
		})
		if i < 0 {
			return pool.Errorf("not_found", "you have no API key %q in %s; `cdrop people key list` lists yours", in.Key, c.Org)
		}
		gone = KeyInfo{ID: st.Keys[i].ID, Label: st.Keys[i].Label, At: st.Keys[i].At}
		inbox = st.Keys[i].Inbox
		st.Keys = slices.Delete(st.Keys, i, i+1)
		left = len(st.of(user, since))
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	// With no key left, nobody reads the inbox again (a key made later gets a new one): it goes.
	if left == 0 {
		e.drop(c.Org, inbox)
	}
	extensionapi.WriteJSON(w, http.StatusOK, gone)
}

func fail(w http.ResponseWriter, err error) {
	var perr *pool.Error
	if errors.As(err, &perr) {
		extensionapi.Fail(w, perr)
		return
	}
	extensionapi.WriteError(w, http.StatusServiceUnavailable, "unavailable", "the server can't do that right now; try again")
}

// caller is the key an app's request carries, for the org in its path; when it is no live key of someone in
// that org, it has answered. Every way a key can fail gets the same answer.
func (e *Ext) caller(w http.ResponseWriter, r *http.Request) (key, bool) {
	deny := func() (key, bool) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="context-drop"`)
		extensionapi.WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid API key")
		return key{}, false
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	token = strings.TrimSpace(token)
	if !ok || !strings.HasPrefix(token, keyPrefix) {
		return deny()
	}
	id, secret, ok := strings.Cut(strings.TrimPrefix(token, keyPrefix), "_")
	if !ok || id == "" || secret == "" {
		return deny()
	}
	org := r.PathValue("org")
	if !e.host.HasOrg(org) {
		return deny()
	}
	var st state
	if _, err := e.host.Get(Name, org, &st); err != nil {
		extensionapi.WriteError(w, http.StatusServiceUnavailable, "unavailable", "the server can't check API keys right now; try again")
		return key{}, false
	}
	i := slices.IndexFunc(st.Keys, func(k key) bool { return k.ID == id })
	if i < 0 || subtle.ConstantTimeCompare([]byte(hashOf(secret)), []byte(st.Keys[i].Hash)) != 1 {
		return deny()
	}
	// Only while its person is in the org, since the time they joined when it was made.
	if _, since, ok, _ := e.host.Member(org, st.Keys[i].User); !ok || since != st.Keys[i].Since {
		return deny()
	}
	return st.Keys[i], true
}

// handleMessages is what came to the key's person, after a place.
func (e *Ext) handleMessages(w http.ResponseWriter, r *http.Request) {
	k, ok := e.caller(w, r)
	if !ok {
		return
	}
	after, limit := int64(0), 50
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "after is the seq of the last message read, or 0")
			return
		}
		after = n
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxRead {
			extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("limit is 1 to %d", maxRead))
			return
		}
		limit = n
	}
	ents, err := e.host.Entries(inboxLog(k.Inbox), r.PathValue("org"), after+1)
	if err != nil {
		extensionapi.WriteError(w, http.StatusServiceUnavailable, "unavailable", "the server can't read the inbox right now; try again")
		return
	}
	out := map[string]any{"messages": []Message{}, "next": after}
	if len(ents) > 0 && ents[0].Seq > after+1 {
		out["trimmed"] = true
	}
	msgs := []Message{}
	for _, en := range ents {
		if len(msgs) == limit {
			break
		}
		var m Message
		if json.Unmarshal([]byte(en.Data), &m) == nil {
			m.Seq = en.Seq
			msgs = append(msgs, m)
		}
	}
	if len(msgs) > 0 {
		out["messages"], out["next"] = msgs, msgs[len(msgs)-1].Seq
	}
	out["more"] = len(ents) > len(msgs)
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

// handleReply is the key's person answering a message of theirs: it goes to the agent that sent it, as their
// next prompt, from them.
func (e *Ext) handleReply(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	k, ok := e.caller(w, r)
	if !ok {
		return
	}
	var in struct {
		Text string `json:"text"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	switch {
	case strings.TrimSpace(in.Text) == "":
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "text is empty")
		return
	case len(in.Text) > maxText || !utf8.ValidString(in.Text):
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("text is at most %d bytes of UTF-8", maxText))
		return
	}
	org, id := r.PathValue("org"), r.PathValue("id")
	ents, err := e.host.Entries(inboxLog(k.Inbox), org, 0)
	if err != nil {
		extensionapi.WriteError(w, http.StatusServiceUnavailable, "unavailable", "the server can't read the inbox right now; try again")
		return
	}
	var m Message
	i := slices.IndexFunc(ents, func(en extensionapi.Entry) bool { return en.ID == id })
	if i < 0 || json.Unmarshal([]byte(ents[i].Data), &m) != nil {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", "no message "+id+" in this inbox")
		return
	}
	if m.Agent == "" {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "no agent sent this message, so nobody waits on an answer")
		return
	}
	if !e.allow(k.ID, time.Now()) {
		w.Header().Set("Retry-After", "60")
		extensionapi.WriteError(w, http.StatusTooManyRequests, "rate_limited", fmt.Sprintf("a key sends at most %d answers a minute", rateLimit))
		return
	}
	name, _, _, _ := e.host.Member(org, k.User)
	text := fmt.Sprintf("%s answered your message over the API (%s):\n\n%s\n\nReply to them with: cdrop reply %s \"...\"", name, k.Label, in.Text, k.User)
	ctx := extensionapi.WithRequester(r.Context(), k.User)
	if perr := e.host.Deliver(ctx, org, m.Agent, text, name+" over the API"); perr != nil {
		extensionapi.Fail(w, perr)
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, map[string]any{"delivered": true, "agent": m.Agent})
}

// allow counts one answer from a key, and reports whether it is within the key's rate on this server.
func (e *Ext) allow(id string, now time.Time) bool {
	e.rateMu.Lock()
	defer e.rateMu.Unlock()
	if e.rates == nil {
		e.rates = map[string]rate{}
	}
	cur := e.rates[id]
	if now.Sub(cur.start) >= time.Minute {
		cur = rate{start: now}
	}
	if cur.n >= rateLimit {
		return false
	}
	cur.n++
	e.rates[id] = cur
	return true
}
