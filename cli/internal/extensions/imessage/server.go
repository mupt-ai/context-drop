// Package imessage lets people talk to the org's agents over iMessage, through a line (a phone number)
// the org rents from Linq (https://linqapp.com), whose Partner API sends and receives iMessages for it.
//
// It is not anyone's own iMessage: an agent speaks from the org's Linq line, and hears only what people
// send to that line. It hears no one by default. An owner allows each person, by phone number, for one
// agent, and that person opts in by messaging the line. It is one person to one agent: group chats are
// neither heard nor answered. It never writes first: an agent answers only in a conversation someone
// wrote to it in, for a day after they last did.
package imessage

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// Name is the extension's name and the capability a mod would need; mods may not send on iMessage.
const Name = "imessage"

// Prefix starts every iMessage send target: "imessage:CHAT_ID".
const Prefix = "imessage:"

const (
	// replyWindow is how long after a person's last message the agent may still answer them.
	replyWindow = 24 * time.Hour
	// An agent sends at most this many messages to one conversation a minute, and a day: a cap well under
	// Linq's 30 a minute, which stops two bots answering each other in a loop.
	sendsPerMinute = 5
	sendsPerDay    = 100
	// A conversation that says more than this in a minute is not passed on.
	inboundPerMinute = 20
	// maxText is the longest message an agent sends.
	maxText = 4000
)

// Ext connects orgs to Linq. The server adds it only when it is turned on.
type Ext struct {
	// API is Linq's Partner API; empty means Linq's own.
	API  string
	HTTP *http.Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	host  extensions.Host
	ready bool
}

// Install is an org's Linq line. Its token and the webhook's signing secret are sealed.
type Install struct {
	Line         string    `json:"line"`
	TokenSealed  string    `json:"token_sealed"`
	SecretSealed string    `json:"secret_sealed"`
	Subscription string    `json:"subscription"`
	Hook         string    `json:"hook"`
	By           string    `json:"by"`
	At           time.Time `json:"at"`
}

// Contact is a person an owner allowed to reach one agent. OptedIn is set when they message the line
// directly, and cleared when they send STOP.
type Contact struct {
	// Ref names the contact to the console, which is shown no more than the end of Handle.
	Ref     string    `json:"ref,omitempty"`
	Handle  string    `json:"handle"`
	Name    string    `json:"name"`
	Agent   string    `json:"agent"`
	OptedIn bool      `json:"opted_in,omitempty"`
	By      string    `json:"by"`
	At      time.Time `json:"at"`
}

// conv is a direct conversation a person wrote to an agent in: whom the agent may answer there, and
// until when. No message text is kept.
type conv struct {
	Chat   string      `json:"chat"`
	Agent  string      `json:"agent"`
	Handle string      `json:"handle"` // the person
	LastIn time.Time   `json:"last_in"`
	In     []time.Time `json:"in,omitempty"`
	Sends  []time.Time `json:"sends,omitempty"`
}

// state is what an org keeps here. Group chats are not kept: an org's state from before had groups and
// group conversations, which are read as nothing (a conversation with no person is answered by nobody),
// and are gone once the state is next written.
type state struct {
	Install  *Install  `json:"install,omitempty"`
	Contacts []Contact `json:"contacts,omitempty"`
	Convs    []conv    `json:"convs,omitempty"`
}

func (st *state) contact(handle string) (*Contact, bool) {
	for i := range st.Contacts {
		if st.Contacts[i].Handle == handle {
			return &st.Contacts[i], true
		}
	}
	return nil, false
}

func (st *state) conv(chat string) (*conv, bool) {
	for i := range st.Convs {
		if st.Convs[i].Chat == chat {
			return &st.Convs[i], true
		}
	}
	return nil, false
}

// forget drops the conversations matching drop, so nobody is answered there any more.
func (st *state) forget(drop func(conv) bool) {
	st.Convs = slices.DeleteFunc(st.Convs, drop)
}

// prune drops the conversations nobody can be answered in: past the reply window, or with no person's
// phone number (a group's, or an email's, from before).
func (st *state) prune(now time.Time) {
	st.forget(func(c conv) bool { return now.Sub(c.LastIn) > replyWindow || !phone.MatchString(c.Handle) })
}

// within returns the times after since.
func within(ts []time.Time, since time.Time) []time.Time {
	return slices.DeleteFunc(slices.Clone(ts), func(t time.Time) bool { return !t.After(since) })
}

// Errors meant for the caller.
var (
	ErrNotConnected = errors.New("this org has no iMessage line; an owner runs `cdrop imessage connect`")
	errTaken        = errors.New("that Linq line is connected to another org")
)

func (e *Ext) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// Name implements extensions.Extension.
func (e *Ext) Name() string { return Name }

// Owns reports whether a target is an iMessage conversation.
func (e *Ext) Owns(target string) bool { return strings.HasPrefix(target, Prefix) }

// Register implements extensions.Extension.
func (e *Ext) Register(mux *http.ServeMux, h extensions.Host) error {
	e.host = h
	err := h.Each(Name, func(org string, data json.RawMessage) error {
		var st state
		if err := json.Unmarshal(data, &st); err != nil {
			return err
		}
		if in := st.Install; in != nil {
			for _, k := range []string{lineKey(in.Line), hookKey(in.Hook)} {
				if err := h.Claim(Name, k, org); err != nil {
					h.Log().Warn("imessage line held by two orgs", "org", org, "err", err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	e.ready = true
	e.Public(mux)
	mux.HandleFunc("POST /v1/{org}/imessage/connect", h.Authed(e.handleConnect))
	mux.HandleFunc("POST /v1/{org}/imessage/disconnect", h.Authed(e.handleDisconnect))
	mux.HandleFunc("POST /v1/{org}/imessage/status", h.Authed(e.handleStatus))
	mux.HandleFunc("POST /v1/{org}/imessage/contacts", h.Authed(e.handleContacts))
	return nil
}

// Public implements extensions.Publisher: Linq delivers webhooks.
func (e *Ext) Public(mux *http.ServeMux) {
	if !e.ready {
		return
	}
	mux.HandleFunc("POST /v1/imessage/events/{hook}", e.handleEvents)
}

func lineKey(line string) string { return "line:" + line }
func hookKey(hook string) string { return "hook:" + hook }

func (e *Ext) get(org string) (state, error) {
	var st state
	_, err := e.host.Get(Name, org, &st)
	return st, err
}

func (e *Ext) update(ctx context.Context, org string, fn func(*state) error) error {
	var st state
	return e.host.Update(ctx, Name, org, &st, func() error { return fn(&st) })
}

// client is the Linq client for an org's line.
func (e *Ext) client(in *Install) (Client, error) {
	tok, err := e.host.Unseal(in.TokenSealed)
	return Client{Token: tok, Base: e.API, HTTP: e.HTTP}, err
}

// note says what came of an event or a send, by reason alone (heard, or why it went nowhere): never its
// text, number, or IDs. The reasons that mean what Slack's do are named as Slack names them.
func (e *Ext) note(reason string) { e.host.Log().Debug("imessage", "reason", reason) }

// Handles are E.164 phone numbers. An Apple ID email is not one: people reach an agent from a phone
// number only.
var (
	phone     = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	chatID    = regexp.MustCompile(`^[0-9A-Za-z-]{8,64}$`)
	phoneJunk = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "")
)

// Normalize returns a phone number as Linq writes it, in E.164.
func Normalize(h string) (string, error) {
	h = strings.TrimSpace(h)
	if p := phoneJunk.Replace(h); !strings.Contains(h, "@") && phone.MatchString(p) {
		return p, nil
	}
	return "", fmt.Errorf("%q is not a phone number in international form, like +15551234567", h)
}

// Mask shows a phone number without giving it away: its last four digits.
func Mask(h string) string {
	if len(h) > 4 {
		return "…" + h[len(h)-4:]
	}
	return "…"
}

func randomID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ConnectRequest connects the org's Linq line.
type ConnectRequest struct {
	Token string `json:"token"`
	Line  string `json:"line"`
}

func (e *Ext) handleConnect(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) {
		return
	}
	var in ConnectRequest
	if !extensions.Decode(w, r, &in) {
		return
	}
	in.Token = strings.TrimSpace(in.Token)
	line, err := Normalize(in.Line)
	if err != nil || !phone.MatchString(line) {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "give the Linq line as a phone number in international form, like +15551234567")
		return
	}
	if in.Token == "" {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "give the Linq API token")
		return
	}
	if !e.host.Approved(w, r, c, Name+".connect", in.Token+"\n"+line) {
		return
	}
	if owner, held, err := e.host.Owner(Name, lineKey(line)); err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	} else if held && owner != c.Org {
		extensions.WriteError(w, http.StatusConflict, "exists", errTaken.Error())
		return
	}
	cl := Client{Token: in.Token, Base: e.API, HTTP: e.HTTP}
	nums, err := cl.PhoneNumbers(r.Context())
	if err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "Linq refused the token: "+err.Error())
		return
	}
	if !slices.ContainsFunc(nums, func(n PhoneNumber) bool { return n.PhoneNumber == line }) {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "that line is not on this Linq account")
		return
	}
	hook := randomID()
	target := strings.TrimRight(e.host.PublicURL(), "/") + "/v1/imessage/events/" + hook + "?version=" + WebhookVersion
	sub, err := cl.Subscribe(r.Context(), target, line)
	if err != nil {
		extensions.WriteError(w, http.StatusBadGateway, "failed", "Linq did not make the webhook: "+err.Error())
		return
	}
	undo := func() { _ = cl.Unsubscribe(context.WithoutCancel(r.Context()), sub.ID) }
	tokSealed, err := e.host.Seal(in.Token)
	var secretSealed string
	if err == nil {
		secretSealed, err = e.host.Seal(sub.Secret)
	}
	if err == nil {
		err = e.host.Claim(Name, lineKey(line), c.Org)
	}
	if err == nil {
		err = e.host.Claim(Name, hookKey(hook), c.Org)
	}
	var old *Install
	if err == nil {
		err = e.update(r.Context(), c.Org, func(st *state) error {
			old = st.Install
			st.Install = &Install{Line: line, TokenSealed: tokSealed, SecretSealed: secretSealed, Subscription: sub.ID, Hook: hook, By: c.Machine, At: e.now().UTC()}
			if old != nil && old.Line != line {
				st.Convs = nil // conversations on the old line can't be answered from this one
			}
			return nil
		})
	}
	if err != nil {
		undo()
		_ = e.host.Release(Name, hookKey(hook), c.Org)
		// The line stays claimed only while the org's install, as it is now, is on it.
		if st, gerr := e.get(c.Org); gerr == nil && (st.Install == nil || st.Install.Line != line) {
			_ = e.host.Release(Name, lineKey(line), c.Org)
		}
		if errors.Is(err, extensions.ErrTaken) {
			extensions.WriteError(w, http.StatusConflict, "exists", errTaken.Error())
			return
		}
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if old != nil {
		e.release(r.Context(), c.Org, old, old.Line != line)
	}
	e.host.Log().Info("imessage connected", "org", c.Org, "by", c.Machine)
	e.host.Connection(r, c.Org, c.Machine, "iMessage", "line "+Mask(line), true)
	extensions.WriteJSON(w, http.StatusOK, map[string]string{"line": line})
}

// release deletes an old install's webhook at Linq and lets go of its hook, and its line too unless the
// org still has it.
func (e *Ext) release(ctx context.Context, org string, in *Install, line bool) {
	if cl, err := e.client(in); err == nil && in.Subscription != "" {
		if err := cl.Unsubscribe(context.WithoutCancel(ctx), in.Subscription); err != nil {
			e.host.Log().Warn("imessage: Linq did not delete the old webhook", "org", org, "err", err)
		}
	}
	_ = e.host.Release(Name, hookKey(in.Hook), org)
	if line {
		_ = e.host.Release(Name, lineKey(in.Line), org)
	}
}

func (e *Ext) handleDisconnect(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) {
		return
	}
	if !e.host.Approved(w, r, c, Name+".disconnect", "") {
		return
	}
	ok, err := e.Disconnect(r.Context(), c.Org)
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if ok {
		e.host.Connection(r, c.Org, c.Machine, "iMessage", "", false)
	}
	extensions.WriteJSON(w, http.StatusOK, map[string]bool{"disconnected": ok})
}

// Disconnect implements extensions.Disconnecter. It forgets everything the org kept here: the line,
// its contacts, and conversations.
func (e *Ext) Disconnect(ctx context.Context, org string) (bool, error) {
	var old *Install
	err := e.update(ctx, org, func(st *state) error {
		old = st.Install
		*st = state{}
		return nil
	})
	if err != nil || old == nil {
		return false, err
	}
	e.release(ctx, org, old, true)
	return true, nil
}

// Status is the org's iMessage setup, with handles masked.
type Status struct {
	Connected bool      `json:"connected"`
	Line      string    `json:"line,omitempty"`
	Contacts  []Contact `json:"contacts"`
}

func (e *Ext) status(org string) (Status, error) {
	st, err := e.get(org)
	if err != nil {
		return Status{}, err
	}
	st.prune(e.now())
	out := Status{Contacts: []Contact{}}
	if st.Install != nil {
		out.Connected, out.Line = true, st.Install.Line
	}
	for _, c := range st.Contacts {
		c.Handle = Mask(c.Handle)
		out.Contacts = append(out.Contacts, c)
	}
	return out, nil
}

func (e *Ext) handleStatus(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) {
		return
	}
	out, err := e.status(c.Org)
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensions.WriteJSON(w, http.StatusOK, out)
}

// BindRequest allows a contact for an agent (Agent, or the persistent agent named Persistent); or with
// Op "revoke", takes it back.
type BindRequest struct {
	Op         string `json:"op"`
	Handle     string `json:"handle,omitempty"`
	Name       string `json:"name,omitempty"`
	Agent      string `json:"agent,omitempty"`
	Persistent string `json:"persistent,omitempty"`
}

// agentOf is the agent a request names, by its full ID: machine/session, a session on the caller's machine,
// or a persistent agent by its name, as the one that has the name now. A contact is kept for that agent
// alone, so none reaches another made under the name after it is removed.
func (e *Ext) agentOf(c extensions.Caller, in BindRequest) (string, error) {
	a, p := strings.TrimSpace(in.Agent), strings.TrimSpace(in.Persistent)
	if p != "" {
		a = persistent.Machine(p)
	}
	if a == "" {
		return "", errors.New("name the agent: --agent machine/session, or --persistent NAME")
	}
	if !strings.Contains(a, "/") && !pool.IsAgentAddress(a) {
		a = c.Machine + "/" + a
	}
	id, perr := e.host.Address(c.Org, a)
	if perr != nil {
		return "", perr
	}
	if _, _, ok := pool.SplitID(id); !ok && p != "" {
		return "", fmt.Errorf("the org has no persistent agent named %s", p)
	} else if !ok {
		return "", fmt.Errorf("%q is not an agent like laptop/cc-1234abcd or agent-ops", a)
	}
	return id, nil
}

func (e *Ext) handleContacts(w http.ResponseWriter, r *http.Request, c extensions.Caller) {
	if !extensions.MachinesOnly(w, c) {
		return
	}
	var in BindRequest
	if !extensions.Decode(w, r, &in) {
		return
	}
	handle, err := Normalize(in.Handle)
	if err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	switch in.Op {
	case "allow":
		var agent, name string
		if agent, err = e.agentOf(c, in); err == nil {
			name, err = contactName(in.Name)
		}
		if err != nil {
			extensions.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		if !e.host.Approved(w, r, c, Name+".allow", handle+"\n"+agent) {
			return
		}
		err = e.allowContact(r.Context(), c.Org, c.Machine, agent, handle, name, true)
	case "revoke":
		err = e.update(r.Context(), c.Org, func(st *state) error {
			st.revoke(func(k Contact) bool { return k.Handle == handle })
			return nil
		})
	default:
		err = fmt.Errorf("unknown op %q", in.Op)
	}
	e.answer(w, r, c, err)
}

// errBound is a contact the console would take from another agent.
var errBound = errors.New("that one reaches another agent: revoke it there first")

// contactName is the name an agent sees for a contact instead of their number.
func contactName(n string) (string, error) {
	n = strings.Join(strings.Fields(n), " ")
	if n == "" || len(n) > 40 {
		return "", errors.New("give the contact a name of up to 40 characters, which the agent sees instead of their number")
	}
	return n, nil
}

// allowContact lets handle reach agent, called name, for by. One that reaches another agent moves to this
// one only when move is set, and starts with none of its conversations there.
func (e *Ext) allowContact(ctx context.Context, org, by, agent, handle, name string, move bool) error {
	return e.update(ctx, org, func(st *state) error {
		if st.Install == nil {
			return ErrNotConnected
		}
		cur, ok := st.contact(handle)
		if !ok {
			st.Contacts = append(st.Contacts, Contact{Handle: handle})
			cur = &st.Contacts[len(st.Contacts)-1]
		} else if cur.Agent != agent {
			if !move {
				return errBound
			}
			st.forget(func(v conv) bool { return v.Handle == handle })
		}
		cur.Name, cur.Agent, cur.By, cur.At = name, agent, by, e.now().UTC()
		cur.Ref = cmp.Or(cur.Ref, "c"+randomID()[:15])
		return nil
	})
}

// revoke takes back the contacts matching, with their conversations, and reports whether there were any.
func (st *state) revoke(contact func(Contact) bool) bool {
	n := len(st.Contacts)
	var handles []string
	st.Contacts = slices.DeleteFunc(st.Contacts, func(k Contact) bool {
		if contact(k) {
			handles = append(handles, k.Handle)
			return true
		}
		return false
	})
	st.forget(func(v conv) bool { return slices.Contains(handles, v.Handle) })
	return len(st.Contacts) < n
}

// Apps implements extensions.Source. An agent has no app of its own on iMessage: people text the org's
// line, and reach the agent once an owner allows them for it.
func (e *Ext) Apps(_ context.Context, org, agent string) extensions.AgentSource {
	out := extensions.AgentSource{Title: "iMessage", Contacts: []extensions.Contact{}}
	st, err := e.get(org)
	if err != nil || st.Install == nil {
		return out
	}
	// The line is the org's own number, which people text: it is shown in full. A contact's is not.
	out.Connected, out.AnswersAs = true, st.Install.Line
	for _, k := range st.Contacts {
		if k.Agent == agent && k.Ref != "" {
			out.Contacts = append(out.Contacts, extensions.Contact{Ref: k.Ref, Name: k.Name, Shown: Mask(k.Handle)})
		}
	}
	return out
}

// AddApp implements extensions.Source: there is no app to add.
func (e *Ext) AddApp(context.Context, string, string, string, string) (extensions.App, error) {
	return extensions.App{}, errors.New("on iMessage an agent answers from the org's line, with no app of its own")
}

// RemoveApp implements extensions.Source: there is no app to remove.
func (e *Ext) RemoveApp(_ context.Context, _, _, name string) error {
	return &pool.Error{Code: "not_found", Message: "on iMessage an agent has no app called " + name}
}

// RemoveApps implements extensions.Source: an agent that is removed is reached by nobody, so the contacts
// it had are taken back, and an agent made later by the same name starts with none.
func (e *Ext) RemoveApps(ctx context.Context, org, agent string) error {
	st, err := e.get(org)
	if err != nil {
		return err
	}
	mine := func(k Contact) bool { return k.Agent == agent }
	if !slices.ContainsFunc(st.Contacts, mine) {
		return nil
	}
	return e.update(ctx, org, func(st *state) error {
		st.revoke(mine)
		return nil
	})
}

// Places implements extensions.Source: an agent is given no places on iMessage.
func (e *Ext) Places(context.Context, string, []string) ([]string, error) {
	return nil, errors.New("an agent is given no places on iMessage, only people")
}

// Allow implements extensions.Allower, for a person in the console.
func (e *Ext) Allow(ctx context.Context, org, by, agent string, c extensions.NewContact) error {
	handle, err := Normalize(c.Address)
	if err != nil {
		return err
	}
	name, err := contactName(c.Name)
	if err != nil {
		return err
	}
	return e.allowContact(ctx, org, by, agent, handle, name, false)
}

// Revoke implements extensions.Allower.
func (e *Ext) Revoke(ctx context.Context, org, agent, ref string) error {
	var found bool
	err := e.update(ctx, org, func(st *state) error {
		found = st.revoke(func(k Contact) bool { return k.Agent == agent && k.Ref == ref })
		return nil
	})
	if err == nil && !found {
		err = &pool.Error{Code: "not_found", Message: "nobody by that reaches it on iMessage"}
	}
	return err
}

// answer writes the org's setup after a change, or the change's error.
func (e *Ext) answer(w http.ResponseWriter, r *http.Request, c extensions.Caller, err error) {
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, ErrNotConnected) {
			code = http.StatusNotFound
		}
		extensions.WriteError(w, code, "bad_request", err.Error())
		return
	}
	e.host.Changed(r, c.Org, c.Machine, "iMessage contacts")
	e.handleStatus(w, r, c)
}

// event is a Linq webhook, as the 2026-02-03 payload version shapes it.
type event struct {
	APIVersion     string  `json:"api_version"`
	WebhookVersion string  `json:"webhook_version"`
	EventType      string  `json:"event_type"`
	EventID        string  `json:"event_id"`
	Data           message `json:"data"`
}

type message struct {
	ID        string `json:"id"`
	Direction string `json:"direction"`
	Chat      struct {
		ID      string `json:"id"`
		IsGroup bool   `json:"is_group"`
		Owner   Handle `json:"owner_handle"`
	} `json:"chat"`
	Sender Handle `json:"sender_handle"`
	Parts  []part `json:"parts"`
}

type part struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

func (e *Ext) handleEvents(w http.ResponseWriter, r *http.Request) {
	hook := r.PathValue("hook")
	org, ok, err := e.host.Owner(Name, hookKey(hook))
	var st state
	if err == nil && ok {
		st, err = e.get(org)
	}
	if err != nil { // Linq retries a 5xx
		extensions.WriteError(w, http.StatusInternalServerError, "failed", "could not read the webhook's org")
		return
	}
	if !ok || st.Install == nil || st.Install.Hook != hook {
		extensions.WriteError(w, http.StatusNotFound, "not_found", "no such webhook")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "unreadable body")
		return
	}
	secret, err := e.host.Unseal(st.Install.SecretSealed)
	if err == nil {
		err = Verify(secret, r.Header, body, e.now())
	}
	if err != nil {
		if errors.Is(err, ErrStale) {
			e.note("stale")
		} else {
			e.note("unverified")
		}
		extensions.WriteError(w, http.StatusUnauthorized, "unauthorized", "bad or unsigned webhook")
		return
	}
	var ev event
	if err := json.Unmarshal(body, &ev); err != nil || ev.EventID == "" {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", "not a Linq event")
		return
	}
	w.WriteHeader(http.StatusOK)
	switch {
	case ev.APIVersion != "v3" || ev.WebhookVersion != WebhookVersion:
		e.note("version")
	case ev.EventType != "message.received":
		e.note("event_type")
	case !e.host.Once(Name, ev.EventID):
		e.note("duplicate")
	default:
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			e.receive(ctx, org, ev.Data)
		}()
	}
}

// stopWords are the messages Linq takes as opting out (https://docs.linqapp.com/channel/imessage/guides/chats/chat-health/).
var stopWords = []string{"stop", "unsubscribe", "optout", "opt out", "opt-out", "cancel", "end", "quit"}

func isStop(text string) bool {
	return slices.Contains(stopWords, strings.ToLower(strings.TrimSpace(text)))
}

// receive passes one message people sent to the line to the agent it is for, when it is for one.
func (e *Ext) receive(ctx context.Context, org string, m message) {
	if m.Direction != "inbound" || m.Sender.IsMe {
		e.note("own_message")
		return
	}
	// One person to one agent: a group chat is heard by nobody, whoever in it wrote and however.
	if m.Chat.IsGroup {
		e.note("group")
		return
	}
	sender, err := Normalize(m.Sender.Handle)
	if err != nil || !chatID.MatchString(m.Chat.ID) {
		e.note("malformed")
		return
	}
	// Another org's line, or this one's, is a bot: answering it could loop.
	if _, ok, _ := e.host.Owner(Name, lineKey(sender)); ok {
		e.note("from_a_line")
		return
	}
	var text strings.Builder
	attachments := 0
	for _, p := range m.Parts {
		switch p.Type {
		case "text":
			if text.Len() > 0 {
				text.WriteString("\n")
			}
			text.WriteString(p.Value)
		default:
			attachments++
		}
	}
	// Each refusal is a reason, not an error: what fn changed on the way to it (an opt-out, a
	// conversation forgotten) is kept.
	var to, name, reason string
	now := e.now()
	err = e.update(ctx, org, func(st *state) error {
		st.prune(now)
		reason = ""
		if st.Install == nil || m.Chat.Owner.Handle != st.Install.Line {
			reason = "other_line"
			return nil
		}
		k, ok := st.contact(sender)
		if !ok {
			reason = "no_binding"
			return nil
		}
		if isStop(text.String()) {
			k.OptedIn = false
			st.forget(func(v conv) bool { return v.Handle == sender })
			reason = "opted_out"
			return nil
		}
		v, ok := st.conv(m.Chat.ID)
		if ok && (v.Handle != sender || v.Agent != k.Agent) {
			// The conversation was someone else's, or another agent's: hear no more of it until it starts over.
			st.forget(func(x conv) bool { return x.Chat == m.Chat.ID })
			reason = "reassigned"
			return nil
		}
		if !ok {
			st.Convs = append(st.Convs, conv{Chat: m.Chat.ID, Agent: k.Agent, Handle: sender})
			v = &st.Convs[len(st.Convs)-1]
		}
		if v.In = append(within(v.In, now.Add(-time.Minute)), now); len(v.In) > inboundPerMinute {
			reason = "inbound_rate"
			return nil
		}
		k.OptedIn = true
		v.LastIn = now
		to, name = k.Agent, k.Name
		return nil
	})
	if err != nil || reason != "" {
		e.note(cmp.Or(reason, "state"))
		return
	}
	e.deliver(ctx, org, to, name, m.Chat.ID, "a direct conversation with the org's iMessage line", text.String(), attachments)
}

func (e *Ext) deliver(ctx context.Context, org, agent, name, chat, where, text string, attachments int) {
	target := Prefix + chat
	var b strings.Builder
	fmt.Fprintf(&b, "iMessage from %s in %s.\nconversation: %s\n", name, where, target)
	fmt.Fprintf(&b, "Answer there: message_imessage with to %q, or `cdrop send %s \"...\"`. Only you can answer, only in this conversation, and only for a day after their last message.\n", target, target)
	if attachments > 0 {
		fmt.Fprintf(&b, "It came with %d attachment(s), not passed on.\n", attachments)
	}
	msg := pool.WithStyle(b.String()+"\n"+text, e.host.Style(org))
	if perr := e.host.Deliver(ctx, org, agent, msg, name+" on iMessage"); perr != nil {
		e.note("not_delivered")
		return
	}
	e.note("heard")
}

// Send implements extensions.Extension. Only the agent someone wrote to answers, in that conversation,
// for a day after their last message: nothing on iMessage starts a conversation.
func (e *Ext) Send(ctx context.Context, c extensions.Caller, target, text, from, replyTo string) (pool.SendResult, *pool.Error) {
	chat := strings.TrimPrefix(target, Prefix)
	if !chatID.MatchString(chat) {
		return pool.SendResult{}, pool.Errorf("bad_request", "%q is not an iMessage conversation like imessage:CHAT_ID", target)
	}
	if c.Mod != "" || replyTo == "" {
		return pool.SendResult{}, pool.Errorf("forbidden", "only an agent answers on iMessage, in a conversation someone started with it")
	}
	text = strings.TrimSpace(text)
	if len(text) > maxText {
		return pool.SendResult{}, pool.Errorf("bad_request", "an iMessage is at most %d characters", maxText)
	}
	now := e.now()
	// The client first, outside the update, which holds the store's write lock: a send that can't reach Linq
	// takes no place in the limits.
	cur, err := e.get(c.Org)
	if err != nil {
		return pool.SendResult{}, pool.Errorf("internal", "%v", err)
	}
	if cur.Install == nil {
		e.note("send_not_found")
		return pool.SendResult{}, pool.Errorf("not_found", "%v", ErrNotConnected)
	}
	cl, err := e.client(cur.Install)
	if err != nil {
		e.note("send_internal")
		return pool.SendResult{}, pool.Errorf("internal", "%v", err)
	}
	err = e.update(ctx, c.Org, func(st *state) error {
		st.prune(now)
		if st.Install == nil {
			return pool.Errorf("not_found", "%v", ErrNotConnected)
		}
		if st.Install.TokenSealed != cur.Install.TokenSealed || st.Install.Line != cur.Install.Line {
			return pool.Errorf("unavailable", "the org's iMessage line changed just now; try again")
		}
		v, ok := st.conv(chat)
		if !ok || v.Agent != replyTo {
			return pool.Errorf("forbidden", "nobody wrote to you there in the last day; on iMessage you only answer people who wrote to you")
		}
		if k, ok := st.contact(v.Handle); v.Handle == "" || !ok || !k.OptedIn || k.Agent != replyTo {
			return pool.Errorf("forbidden", "that person is no longer a contact of yours")
		}
		if len(within(v.Sends, now.Add(-time.Minute))) >= sendsPerMinute || len(within(v.Sends, now.Add(-24*time.Hour))) >= sendsPerDay {
			return pool.Errorf("refused", "too many messages to that conversation; wait for them to answer")
		}
		v.Sends = append(within(v.Sends, now.Add(-24*time.Hour)), now)
		return nil
	})
	if err != nil {
		var pe *pool.Error
		if errors.As(err, &pe) {
			e.note("send_" + pe.Code)
			return pool.SendResult{}, pe
		}
		return pool.SendResult{}, pool.Errorf("internal", "%v", err)
	}
	key := randomID()
	_, err = cl.Send(ctx, chat, text, key)
	if Retryable(err) {
		_, err = cl.Send(ctx, chat, text, key) // the same key: Linq sends it once
	}
	if err != nil {
		e.refused(ctx, c.Org, chat, now, err)
		return pool.SendResult{}, sendError(err)
	}
	return pool.SendResult{ID: target, Delivered: true, Via: Name}, nil
}

// refused gives back what a send Linq refused had taken, as nothing was sent: its place in the conversation's
// limits, so a refusal or a rate limit costs no real reply; and when Linq says they opted out, their opt-in and
// conversations, as STOP does, so nothing more is tried until they write again. A send that may have gone (a
// 5xx or no answer) keeps its place.
func (e *Ext) refused(ctx context.Context, org, chat string, at time.Time, err error) {
	var le *Error
	if !errors.As(err, &le) || le.Status >= 500 {
		return
	}
	if uerr := e.update(ctx, org, func(st *state) error {
		v, ok := st.conv(chat)
		if !ok {
			return nil
		}
		if i := slices.IndexFunc(v.Sends, at.Equal); i >= 0 {
			v.Sends = slices.Delete(v.Sends, i, i+1)
		}
		if le.Status == http.StatusForbidden && le.Code == 2024 {
			handle := v.Handle
			if k, ok := st.contact(handle); ok {
				k.OptedIn = false
			}
			st.forget(func(x conv) bool { return x.Handle == handle })
		}
		return nil
	}); uerr != nil {
		e.note("state")
	}
}

func sendError(err error) *pool.Error {
	var le *Error
	if errors.As(err, &le) {
		switch {
		case le.Status == http.StatusTooManyRequests:
			return pool.Errorf("unavailable", "Linq is rate limiting this conversation; try again in %s", max(le.RetryAfter, time.Second))
		case le.Status == http.StatusForbidden && le.Code == 2024:
			return pool.Errorf("forbidden", "they opted out (STOP); they opt back in by writing again")
		case le.Status == http.StatusForbidden:
			return pool.Errorf("forbidden", "Linq would not send it (error %d)", le.Code)
		}
	}
	return pool.Errorf("failed", "%v", err)
}

// Summary implements extensions.Summarizer.
func (e *Ext) Summary(_ context.Context, org string) extensions.Summary {
	out := extensions.Summary{Title: "iMessage", Setup: "cdrop imessage connect --line +15551234567"}
	st, err := e.get(org)
	if err != nil {
		out.Detail = "Could not read the org's iMessage state."
		return out
	}
	if st.Install == nil {
		return out
	}
	out.Connected, out.Setup = true, ""
	out.Since, out.By = st.Install.At, st.Install.By
	out.Facts = []extensions.Fact{{Label: "Line", Value: st.Install.Line + " through Linq"},
		{Label: "Contacts", Value: fmt.Sprint(len(st.Contacts))}}
	return out
}
