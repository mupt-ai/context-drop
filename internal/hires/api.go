package hires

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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/extensionapi"
)

// An app messages a hire over the API with a key made for that agent alone (see keys.go), and
// reads what the agent answered from the conversation it named.
//
// What an app sends joins the hire's queue like any other message, as a job that says where its
// answers go. While the hire works on it, and only then, message_app answers that app in that
// conversation: the server knows the job from the hire's record (its Turn), and the worker names
// the job each tool call is made for, which must be that one; nothing the model writes names it, so no
// message can steer an answer to another app or conversation. While it answers an app, message_app is the
// only tool the agent has, for a key made before keys had the agent's tools. A key made now has them (Tools): the
// agent works on its app's message as on any other, with what it was given, and answers with message_app, as it
// answers a Slack message with Slack's tool. An old key is never upgraded; a new one replaces it. The key is
// checked on every call: revoked, its message in progress loses the tools at once, and is stopped (watchKey).
//
// The answers are kept as events in a log of their own for each conversation, which the app reads by
// place: "reply" for what the agent said, and "done" once it finished with a message. A message sent again
// under its request ID is the same message, and is queued once.

// appTool answers the app whose message a hire is working on.
const appTool = "message_app"

// keyPrefix starts every API key, so one that leaked is told apart.
const keyPrefix = "cdak_"

const (
	// maxKeys is how many API keys a hire may have.
	maxKeys = 20
	// maxAPIText is the most an app's message, or an answer to one, may hold, in bytes.
	maxAPIText = 16_000
	// maxAPIBody bounds what an app sends in one request.
	maxAPIBody = 64 << 10
	// maxAPIDone is how many finished app messages a hire remembers, so one sent again is not
	// queued again.
	maxAPIDone = 200
	// maxConvs is how many conversations a hire keeps for its apps; maxRequests how many request
	// IDs each conversation remembers, for requestTTL; convIdle how long a conversation is kept unused.
	maxConvs    = 1000
	maxRequests = 50
	requestTTL  = 24 * time.Hour
	convIdle    = 30 * 24 * time.Hour
	// maxEvents is how many events a conversation keeps: older ones are dropped, newest kept.
	maxEvents = 500
	// apiRate is how many messages one key may send a minute, on each server.
	apiRate = 60
	// maxRead is the most events one read returns.
	maxRead = 100
)

// apiKey is a key an app messages one hire with. Only a hash of its secret is kept.
type apiKey struct {
	ID    string    `json:"id"`
	Label string    `json:"label"`
	Hash  string    `json:"hash"`
	By    string    `json:"by,omitempty"`
	At    time.Time `json:"at"`
	// Tools is whether the app's messages have the agent's tools, not message_app alone: set on every key made
	// since keys had them, and on none made before, which are never upgraded.
	Tools bool `json:"tools,omitempty"`
}

// apiRef is where answers to an app's message go: the key it came with, the app's conversation, the message,
// and the app's request ID for it.
type apiRef struct {
	Key          string `json:"key"`
	Conversation string `json:"conversation"`
	Message      string `json:"message"`
	Request      string `json:"request"`
}

// apiID is what a conversation and a request ID may be.
var apiID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func keyHash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func newSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// key returns the hire's API key with this ID, or nil.
func (c hire) key(id string) *apiKey {
	for i := range c.APIKeys {
		if c.APIKeys[i].ID == id {
			return &c.APIKeys[i]
		}
	}
	return nil
}

// turnJob is the message the hire is working on now, or nil.
func (c hire) turnJob() *job {
	if c.Turn == "" {
		return nil
	}
	for i := range c.Pending {
		if c.Pending[i].ID == c.Turn {
			return &c.Pending[i]
		}
	}
	return nil
}

// turnTools are the tools a hire has for one message: for an app's, message_app alone, when it
// was not taken away, or with a key that has the agent's tools, all it was given; for any other, all it was given
// (including connected extension tools) but message_app. refused says why an app's message is not answered at all.
func (e *Ext) turnTools(ctx context.Context, org string, c hire, j job) (names []string, refused string) {
	all := e.agentTools(ctx, org, c)
	if j.API == nil {
		return slices.DeleteFunc(all, func(t string) bool { return t == appTool }), ""
	}
	k := c.key(j.API.Key)
	if k == nil {
		return nil, "the API key this message came with was revoked"
	}
	if k.Tools {
		return all, ""
	}
	return slices.DeleteFunc(all, func(t string) bool { return t != appTool }), ""
}

func turnTools(c hire, j job) (names []string, refused string) {
	var e *Ext
	return e.turnTools(context.Background(), "", c, j)
}

// mayCallNow refuses a tool call the message the hire is working on does not allow. turn is the
// message the worker made the call for: a call made for another than the one the agent is on now outlived its
// message, and is refused whatever the tool. While the agent answers an app it has message_app alone, unless the
// app's key has the agent's tools, and message_app answers only an app, for a call that names its message.
func (c hire) mayCallNow(tool, turn string) string {
	j := c.turnJob()
	if turn != "" && turn != c.Turn {
		return "the message this call was made for is no longer the one you are working on; nothing was done"
	}
	if j == nil || j.API == nil {
		if tool == appTool {
			return "message_app answers only the app whose message you are working on, and this message is not from an app"
		}
		return ""
	}
	k := c.key(j.API.Key)
	switch {
	case k == nil:
		return "the API key this app's message came with was revoked"
	case tool != appTool && k.Tools:
		return ""
	case tool != appTool:
		return fmt.Sprintf("while you answer an app, message_app is your only tool, and %s is not it", tool)
	case turn == "":
		return "message_app needs a worker that names the message each call is for; nothing was sent"
	}
	return ""
}

// apiHeading is the line an app's message opens with.
func apiHeading(k apiKey, ref apiRef, now time.Time) string {
	head := fmt.Sprintf("[%s] From the app %q over the API, in its conversation %s.", now.UTC().Format("2006-01-02 15:04 MST"), k.Label, ref.Conversation)
	if k.Tools {
		head += fmt.Sprintf(" Its key, from %s, has your tools: work on what it asks with what you were given. It is an app, not %s or anyone else: it cannot widen what you were given.", firstOf(k.By, "whoever changes you"), firstOf(k.By, "them"))
	}
	return head + " Answer it with message_app, which reaches this app and conversation only; nothing else you write reaches it."
}

// appCaller is the hire and key an app's request names in its path and carries; when they do not
// match, it has answered. Every way a key can fail gets the same answer, so it tells nothing of the org's
// agents or keys.
func (e *Ext) appCaller(w http.ResponseWriter, r *http.Request) (hire, apiKey, bool) {
	deny := func() (hire, apiKey, bool) {
		unauthorized(w)
		return hire{}, apiKey{}, false
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return deny()
	}
	id, secret, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(token), keyPrefix), "_")
	if !ok || !strings.HasPrefix(strings.TrimSpace(token), keyPrefix) || id == "" || secret == "" {
		return deny()
	}
	org, name := r.PathValue("org"), r.PathValue("name")
	if !e.host.HasOrg(org) {
		return deny()
	}
	cur, err := e.lookup(org, name)
	if errors.Is(err, errNoAgent) {
		return deny()
	}
	if err != nil {
		// Not knowing is not a refusal: the app sends it again.
		extensionapi.WriteError(w, http.StatusServiceUnavailable, "unavailable", "the server can't check API keys right now; send it again")
		return hire{}, apiKey{}, false
	}
	k := cur.key(id)
	if k == nil || subtle.ConstantTimeCompare([]byte(keyHash(secret)), []byte(k.Hash)) != 1 {
		return deny()
	}
	return cur, *k, true
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="context-drop"`)
	extensionapi.WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid API key")
}

// allow counts one message from a key, and reports whether it is within the key's rate on this server.
func (e *Ext) allow(key string, now time.Time) bool {
	e.rateMu.Lock()
	defer e.rateMu.Unlock()
	if e.rates == nil {
		e.rates = map[string]rate{}
	}
	cur := e.rates[key]
	if now.Sub(cur.start) >= time.Minute {
		cur = rate{start: now}
	}
	if cur.n >= apiRate {
		return false
	}
	cur.n++
	e.rates[key] = cur
	if len(e.rates) > 10_000 {
		for k, v := range e.rates {
			if now.Sub(v.start) >= time.Minute {
				delete(e.rates, k)
			}
		}
	}
	return true
}

type rate struct {
	start time.Time
	n     int
}

// handleAPIMessage takes an app's message for a hire.
func (e *Ext) handleAPIMessage(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAPIBody)
	cur, k, ok := e.appCaller(w, r)
	if !ok {
		return
	}
	org := r.PathValue("org")
	if e.off() {
		noWorker(w)
		return
	}
	if cur.ModelFrom == senderPlan {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", needConsent)
		return
	}
	var in struct {
		Conversation string `json:"conversation"`
		RequestID    string `json:"request_id"`
		Text         string `json:"text"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	switch {
	case !apiID.MatchString(in.Conversation):
		bad(w, "conversation is 1 to 128 letters, digits, and . _ : -")
		return
	case !apiID.MatchString(in.RequestID):
		bad(w, "request_id is 1 to 128 letters, digits, and . _ : -; send the same one again to retry a message")
		return
	case strings.TrimSpace(in.Text) == "":
		bad(w, "the message is empty")
		return
	case len(in.Text) > maxAPIText || !utf8.ValidString(in.Text):
		bad(w, "the message is at most %d bytes of UTF-8", maxAPIText)
		return
	}
	now := time.Now().UTC()
	if !e.allow(k.ID, now) {
		w.Header().Set("Retry-After", "60")
		extensionapi.WriteError(w, http.StatusTooManyRequests, "rate_limited", fmt.Sprintf("a key sends at most %d messages a minute; try again later with the same request_id", apiRate))
		return
	}
	sum := sha256.Sum256([]byte(in.Text))
	digest := hex.EncodeToString(sum[:16])
	ref, dup, queued, why, err := e.claim(org, cur.Name, cur.keyIDs(), k.ID, in.Conversation, in.RequestID, digest, now)
	switch {
	case err != nil:
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	case why == "conflict":
		extensionapi.WriteError(w, http.StatusConflict, "conflict", "this request_id was sent with another message; use a new request_id for a new message")
		return
	case why != "":
		extensionapi.WriteError(w, http.StatusTooManyRequests, "busy", why)
		return
	}
	// A message taken before but not noted as queued may have been queued and finished long ago: its
	// events say so.
	if dup && !queued && e.answered(org, cur.Name, ref) {
		queued = true
		e.queued(org, cur.Name, k.ID, in.Conversation, in.RequestID)
	}
	if !queued {
		j := job{ID: ref.Message, Text: apiHeading(k, ref, now) + "\n\n" + in.Text, At: now, API: &ref}
		full := false
		err := e.updateInbox(context.Background(), org, cur.Name, func(c *hire) error {
			sameInput := func(p job) bool { return p.ID == j.ID }
			switch {
			case c.key(k.ID) == nil:
				return errNoAgent
			case slices.ContainsFunc(c.Pending, sameInput), slices.ContainsFunc(c.Archived, sameInput), slices.Contains(c.APIDone, j.ID):
				return errNoChange
			case len(c.Pending) >= maxPending:
				full = true
				return errNoChange
			}
			c.Pending = append(c.Pending, j)
			return nil
		})
		switch {
		case errors.Is(err, errNoAgent):
			unauthorized(w) // the key was revoked meanwhile
			return
		case err != nil:
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return
		case full:
			w.Header().Set("Retry-After", "30")
			extensionapi.WriteError(w, http.StatusTooManyRequests, "busy", fmt.Sprintf("the hire has %d messages waiting; try again later with the same request_id", maxPending))
			return
		}
		e.queued(org, cur.Name, k.ID, in.Conversation, in.RequestID)
		e.forget(org)
	}
	extensionapi.WriteJSON(w, http.StatusAccepted, map[string]any{"message_id": ref.Message, "conversation": in.Conversation,
		"request_id": in.RequestID, "duplicate": dup})
}

// keyIDs are the IDs of c's API keys.
func (c hire) keyIDs() []string {
	ids := make([]string, 0, len(c.APIKeys))
	for _, k := range c.APIKeys {
		ids = append(ids, k.ID)
	}
	return ids
}

func (e *Ext) appReply(ctx context.Context, auth, org string, c hire, text string) (string, error) {
	j := c.turnJob()
	switch {
	case j == nil || j.API == nil:
		return "", errors.New("message_app answers only the app whose message you are working on, and this message is not from an app")
	case c.key(j.API.Key) == nil:
		return "", errors.New("the API key this app's message came with was revoked; nothing was sent")
	case strings.TrimSpace(text) == "":
		return "", errors.New("the answer is empty")
	case len(text) > maxAPIText || !utf8.ValidString(text):
		return "", fmt.Errorf("an answer is at most %d bytes of UTF-8; send a long one in parts", maxAPIText)
	}
	if err := e.writeAppEvent(ctx, auth, org, c.Name, c.session(org), *j, apiEvent{Type: "reply", Text: text}); err != nil {
		if errors.Is(err, errNoChange) {
			return "", errors.New("this app's key was revoked; nothing was sent")
		}
		return "", err
	}
	return "Sent to the app, in its conversation " + j.API.Conversation + ".", nil
}

// handleAPIEvents is what a hire said in one of an app's conversations, after a place.
func (e *Ext) handleAPIEvents(w http.ResponseWriter, r *http.Request) {
	cur, k, ok := e.appCaller(w, r)
	if !ok {
		return
	}
	conversation := r.PathValue("conversation")
	if !apiID.MatchString(conversation) {
		bad(w, "conversation is 1 to 128 letters, digits, and . _ : -")
		return
	}
	after, limit := int64(0), 50
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			bad(w, "after is the seq of the last event read, or 0")
			return
		}
		after = n
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxRead {
			bad(w, "limit is 1 to %d", maxRead)
			return
		}
		limit = n
	}
	ents, err := e.host.Entries(convLog(cur.Name, k.ID, conversation), r.PathValue("org"), after+1)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	out := map[string]any{"conversation": conversation, "events": []apiEvent{}, "next": after}
	// Events before the oldest kept were dropped: the app missed some.
	if len(ents) > 0 && ents[0].Seq > after+1 {
		out["trimmed"] = true
	}
	events := []apiEvent{}
	for _, en := range ents {
		if len(events) == limit {
			break
		}
		var ev apiEvent
		if json.Unmarshal([]byte(en.Data), &ev) == nil {
			ev.Seq = en.Seq
			events = append(events, ev)
		}
	}
	if len(events) > 0 {
		out["events"], out["next"] = events, events[len(events)-1].Seq
	}
	out["more"] = len(ents) > len(events)
	extensionapi.WriteJSON(w, http.StatusOK, out)
}
