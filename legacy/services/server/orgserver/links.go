package orgserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/services/server/db"
)

// A link is one way a person is notified of what is sent to them: a browser (push.go), an account they have
// where one of the org's extensions reaches people, or an app of theirs that reads their
// messages with their API key. It counts once they have opened the link in a test message sent there, signed
// in, which proves both that it works and that it is theirs: what they then say from that account is a person's.
//
// Only a person signed in to the console makes, prefers, and removes their links. An agent runs cdrop with its
// person's machine credential, so if that could do it, an agent could have their messages sent to itself.

const linkSchema = `
CREATE TABLE IF NOT EXISTS links (
	id TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	user_id TEXT NOT NULL,
	channel TEXT NOT NULL,
	address TEXT NOT NULL,
	sealed TEXT NOT NULL DEFAULT '',
	label TEXT NOT NULL,
	verified BIGINT NOT NULL DEFAULT 0,
	preferred BOOLEAN NOT NULL DEFAULT FALSE,
	created BIGINT NOT NULL,
	token_hash TEXT NOT NULL DEFAULT '',
	token_expires BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS links_person ON links(org, user_id);
CREATE INDEX IF NOT EXISTS links_address ON links(org, channel, address)`

// Channels the server has itself; any other is an extension's, by its name.
const (
	channelBrowser = "browser"
	channelApp     = "app"
)

const (
	// maxLinks is how many links one person has in an org.
	maxLinks = 20
	// testTTL is how long the link in a test message works.
	testTTL = time.Hour
)

// Link is one way a person is notified, as they see it.
type Link struct {
	ID string `json:"id"`
	// Channel is browser, app, or an extension's name, and Label what the person knows this one by.
	Channel string `json:"channel"`
	Label   string `json:"label"`
	// Verified is when they opened its test message, in Unix milliseconds; 0 for one not in use yet.
	Verified  int64 `json:"verified,omitempty"`
	Preferred bool  `json:"preferred,omitempty"`
	Created   int64 `json:"created"`
	// org and address are where it leads: a send target the extension owns, or a hash of the endpoint of a
	// browser's push subscription, which is sealed.
	org, address, sealed string
}

// Links are a person's links in an org they are in, in the order a message to them tries them.
func (s *Store) Links(org, userID string) ([]Link, error) {
	rows, err := s.db.Query(`SELECT l.id, l.org, l.channel, l.address, l.sealed, l.label, l.verified, l.preferred, l.created
		FROM links l JOIN org_members m ON m.org = l.org AND m.user_id = l.user_id
		WHERE l.org = ? AND l.user_id = ? ORDER BY l.preferred DESC, l.created, l.id`, org, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Link{}
	for rows.Next() {
		var l Link
		if err := rows.Scan(&l.ID, &l.org, &l.Channel, &l.address, &l.sealed, &l.Label, &l.Verified, &l.Preferred, &l.Created); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// linkedPerson is the person in the org whose verified link an account is, or "".
func (s *Store) linkedPerson(org, channel, address string) (userID string) {
	_ = s.db.QueryRow(`SELECT l.user_id FROM links l JOIN org_members m ON m.org = l.org AND m.user_id = l.user_id
		WHERE l.org = ? AND l.channel = ? AND l.address = ? AND l.verified > 0`, org, channel, address).Scan(&userID)
	return userID
}

// linkedBy reports whether a person has a verified link on a channel: the account they wrote from there, when
// the extension says it was them, as it found them by it (linkedPerson).
func (s *Store) linkedBy(org, userID, channel string) bool {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM links l JOIN org_members m ON m.org = l.org AND m.user_id = l.user_id
		WHERE l.org = ? AND l.user_id = ? AND l.channel = ? AND l.verified > 0`, org, userID, channel).Scan(&n)
	return err == nil && n > 0
}

// addLink adds a link nobody has verified yet to a person's, in place of another such one to the same address. One
// they have verified stays as it is: a browser or an account added twice is one link.
func (s *Store) addLink(org, userID, channel, address, sealed, label string) (Link, error) {
	label = cmp.Or(clip(strings.Join(strings.Fields(label), " "), 80), channel)
	l := Link{ID: "link_" + newID(), Channel: channel, Label: label, Created: time.Now().UnixMilli(), org: org, address: address, sealed: sealed}
	err := s.inOrg(org, func(tx *db.Tx) error {
		if _, err := tx.Exec(`DELETE FROM links WHERE org = ? AND user_id = ? AND channel = ? AND address = ? AND verified = 0`, org, userID, channel, address); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT id, sealed, label, verified, preferred, created FROM links WHERE org = ? AND user_id = ? AND channel = ? AND address = ? AND address <> ''`,
			org, userID, channel, address).Scan(&l.ID, &l.sealed, &l.Label, &l.Verified, &l.Preferred, &l.Created); !db.NoRows(err) {
			return err
		}
		var links int
		if err := tx.QueryRow(`SELECT count(*) FROM links WHERE org = ? AND user_id = ?`, org, userID).Scan(&links); err != nil {
			return err
		}
		if links >= maxLinks {
			return &refusedError{"you have the most ways to be notified there can be; remove one first"}
		}
		_, err := tx.Exec(`INSERT INTO links (id, org, user_id, channel, address, sealed, label, created) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			l.ID, org, userID, channel, address, sealed, l.Label, l.Created)
		return err
	})
	return l, err
}

// verifyLink uses up a test message's token, for the person whose link it tests. An account belongs to
// whoever proved it last, so it is no one else's link any more.
func (s *Store) verifyLink(token, userID string) (l Link, err error) {
	gone := &goneError{Code: "expired", Msg: "this link was used, has expired, or is for someone else; send another test from the console"}
	if err := s.db.QueryRow(`SELECT org FROM links WHERE token_hash = ? AND user_id = ?`, hash(token), userID).Scan(&l.org); db.NoRows(err) {
		return l, gone
	} else if err != nil {
		return l, err
	}
	// Holding the org's row, as two people proving one address at once each take away the other's link.
	err = s.inOrg(l.org, func(tx *db.Tx) error {
		now := time.Now().UnixMilli()
		err := tx.QueryRow(`UPDATE links SET verified = ?, token_hash = '' WHERE token_hash = ? AND token_expires > ? AND user_id = ?
			AND org IN (SELECT org FROM org_members WHERE user_id = ?) RETURNING id, channel, address, label`,
			now, hash(token), now, userID, userID).Scan(&l.ID, &l.Channel, &l.address, &l.Label)
		if db.NoRows(err) {
			return gone
		}
		if err != nil || l.address == "" {
			return err
		}
		_, err = tx.Exec(`DELETE FROM links WHERE org = ? AND channel = ? AND address = ? AND id <> ?`, l.org, l.Channel, l.address, l.ID)
		return err
	})
	return l, err
}

// testLink sends a test message over a person's link, whose link to the console verifies it: a few dozen an hour from
// one person.
func (s *Server) testLink(r *http.Request, userID string, l Link) error {
	if !s.devices.allow("test:"+userID, approvalStarts) {
		return agentapi.Errorf("rate_limited", "too many test messages; try again in an hour")
	}
	token := secret()
	if err := s.store.exec(`UPDATE links SET token_hash = ?, token_expires = ? WHERE org = ? AND user_id = ? AND id = ?`,
		hash(token), time.Now().Add(testTTL).UnixMilli(), l.org, userID, l.ID); err != nil {
		return err
	}
	page := "/reached/" + token
	text := "Open this to be notified here: " + s.consoleOrigin(r) + page
	if l.Channel == channelApp {
		_, err := s.keepMessage(l.org, Message{Kind: kindSend, From: Member{Name: "Context Drop"}, To: s.members(l.org)(userID), Text: text})
		return err
	}
	if err := s.notify(r.Context(), l, sdk.NewCaller(l.org, "", "", nil), notice{From: "Context Drop", Text: text, Open: page}); err != nil {
		return agentapi.Errorf("failed", "the test message was not taken: %v", err)
	}
	return nil
}

// addTested adds a link and sends its test message, or adds none when that does not go.
func (s *Server) addTested(r *http.Request, org, userID, channel, address, sealed, label string) (Link, error) {
	l, err := s.store.addLink(org, userID, channel, address, sealed, label)
	if err != nil {
		return l, err
	}
	if err := s.testLink(r, userID, l); err != nil {
		_ = s.store.exec(`DELETE FROM links WHERE id = ? AND verified = 0`, l.ID)
		return l, err
	}
	return l, nil
}

// notice is what a person is told of a message to them.
type notice struct {
	From string `json:"from"`
	Text string `json:"text"`
	// ID is the message's; a test message has Open instead, the page of the console that verifies the link.
	ID   string `json:"id,omitempty"`
	Open string `json:"open,omitempty"`
	// agent is the one that sent it, which an extension routes the person's answer back to.
	agent string
}

// notify tells a person of a message over one of their links.
func (s *Server) notify(ctx context.Context, l Link, c sdk.Caller, n notice) error {
	switch l.Channel {
	case channelApp:
		return nil // the app asks for messages itself (GET /v1/messages)
	case channelBrowser:
		return s.push(ctx, l, n)
	}
	s.syncOrgExtensions(l.org)
	ext, ok := s.registry().Get(l.org, l.Channel)
	if !ok || !ext.Owns(l.address) {
		return fmt.Errorf("this server has no %s", l.Channel)
	}
	if _, perr := ext.Send(ctx, c, l.address, n.Text, n.From, n.agent); perr != nil {
		return perr
	}
	return nil
}

// sendToPerson keeps a message for a person, and notifies them over the first of their links that takes it,
// the one they prefer first. Reaching none is no error: the message waits for them, and the result says why.
func (s *Server) sendToPerson(ctx context.Context, a author, m Message) agentapi.SendResult {
	res := agentapi.SendResult{ID: m.To.ID}
	id, err := s.keepMessage(a.org, m)
	if err != nil {
		s.log.Warn("keeping a message", "org", a.org, "err", err)
		res.Error = agentapi.Errorf("failed", "the message could not be saved for %s", m.To.Name)
		return res
	}
	res.Message = id
	if m.web && !m.Human {
		s.store.ClearWebTyping(a.org, m.From.ID, conversationID(m.From.ID, m.To.ID))
		res.Delivered, res.Via = true, "website"
		return res
	}
	links, err := s.store.Links(a.org, m.To.ID)
	if err != nil {
		s.log.Warn("links", "org", a.org, "err", err)
	}
	links = slices.DeleteFunc(links, func(l Link) bool { return l.Verified == 0 })
	res.Reason = m.To.Name + " could not be notified"
	if len(links) == 0 && err == nil {
		res.Reason = m.To.Name + " has not set up notifications"
	}
	n := notice{From: s.shownAs(a), Text: m.Text, ID: id, agent: a.agent()}
	for _, l := range links {
		// A mod reaches people only through the extensions it was given.
		if l.Channel != channelApp && l.Channel != channelBrowser && !a.caller.May(l.Channel) {
			continue
		}
		if err := s.notify(ctx, l, a.caller, n); err != nil {
			s.log.Info("not notified", "org", a.org, "channel", l.Channel, "err", err)
			continue
		}
		res.Delivered, res.Via, res.Reason = true, l.Channel, ""
		if err := s.store.exec(`UPDATE messages SET via = ? WHERE org = ? AND id = ?`, l.Channel, a.org, id); err != nil {
			s.log.Warn("keeping a message", "org", a.org, "err", err)
		}
		break
	}
	return res
}

// LinkAccount implements sdk.Host.
func (h host) LinkAccount(r *http.Request, org, userID, address, label string) error {
	if ext, ok := h.s.registry().Get(org, h.ext); !ok || !ext.Owns(address) || h.s.store.Role(org, userID) == "" {
		return errors.New("that account cannot be linked")
	}
	_, err := h.s.addTested(r, org, userID, h.ext, address, "", label)
	return err
}

// UnlinkAccounts implements sdk.Host.
func (h host) UnlinkAccounts(org string) error {
	return h.s.store.exec(`DELETE FROM links WHERE org = ? AND channel = ?`, org, h.ext)
}

// LinkedPerson implements sdk.Host.
func (h host) LinkedPerson(org, address string) string {
	return h.s.store.linkedPerson(org, h.ext, address)
}

func (s *Server) registerLinks(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/links", s.webAPI(person, s.handleWebLinks))
	mux.HandleFunc("POST /api/links", s.webAPI(person, s.handleWebAddLink))
	mux.HandleFunc("POST /api/links/{id}/test", s.webAPI(person, s.handleWebTestLink))
	mux.HandleFunc("PUT /api/links/{id}/prefer", s.webAPI(person, s.handleWebPreferLink))
	mux.HandleFunc("DELETE /api/links/{id}", s.webAPI(person, s.handleWebRemoveLink))
	// The page only shows: what opens links to preview them must not verify one.
	mux.HandleFunc("GET /reached/{token}", s.console(s.handleConsole))
	mux.HandleFunc("POST /api/reached/{token}", s.webAPI(person, s.handleWebReached))
}

// webChannel is a way to be notified that a person may add, as the console offers it.
type webChannel struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	// Off says why it cannot be added now; empty when it can.
	Off string `json:"off,omitempty"`
	// Key is the server's public key, which a browser subscribes with.
	Key string `json:"key,omitempty"`
	// SignIn is set for an account at an extension's provider, which is added by signing in there:
	// POST /api/connections/{name}/items/account/connect answers with where.
	SignIn bool `json:"sign_in,omitempty"`
}

// handleWebLinks lists the person's own links, and the ways they may add.
func (s *Server) handleWebLinks(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	links, err := s.store.Links(org, c.user.ID)
	if err != nil {
		storeError(w, err)
		return
	}
	browser := webChannel{Name: channelBrowser, Title: "This Browser"}
	if key, err := s.pushKey(); err != nil {
		browser.Off = err.Error()
	} else {
		browser.Key = key.public()
	}
	channels := []webChannel{browser}
	for _, e := range s.Extensions {
		b, on := s.registry().Get("", e.Name())
		if _, ok := e.(sdk.ItemConnecter); !ok || !on {
			continue
		}
		ch := webChannel{Name: e.Name(), Title: b.Manifest().DisplayTitle(), SignIn: true}
		if sum, ok := b.Summary(r.Context(), org); !ok || !sum.Connected {
			ch.Off = ch.Title + " is not connected to " + org
		}
		channels = append(channels, ch)
	}
	channels = append(channels, webChannel{Name: channelApp, Title: "My Own App"})
	writeJSON(w, http.StatusOK, map[string]any{"links": links, "channels": channels})
}

// handleWebAddLink adds a browser or an app of the person's, and sends it a test message. An account at an
// extension's provider is added by signing in there (LinkAccount).
func (s *Server) handleWebAddLink(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Channel      string       `json:"channel"`
		Label        string       `json:"label"`
		Subscription subscription `json:"subscription"`
	}
	if !decode(w, r, &in) {
		return
	}
	var address, sealed string
	var err error
	switch in.Channel {
	case channelApp:
	case channelBrowser:
		if sealed, err = s.sealSubscription(in.Subscription); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		address = hash(in.Subscription.Endpoint)
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "channel is browser or app")
		return
	}
	l, err := s.addTested(r, org, c.user.ID, in.Channel, address, sealed, in.Label)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, l)
}

// ownLink is the link of the person's that a request names; when there is none, it has answered.
func (s *Server) ownLink(w http.ResponseWriter, r *http.Request, c webCaller) (Link, bool) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return Link{}, false
	}
	links, err := s.store.Links(org, c.user.ID)
	if err != nil {
		storeError(w, err)
		return Link{}, false
	}
	i := slices.IndexFunc(links, func(l Link) bool { return l.ID == r.PathValue("id") })
	if i < 0 {
		writeError(w, http.StatusNotFound, "not_found", "you have no such way to be notified")
		return Link{}, false
	}
	return links[i], true
}

func (s *Server) handleWebTestLink(w http.ResponseWriter, r *http.Request, c webCaller) {
	l, ok := s.ownLink(w, r, c)
	if !ok {
		return
	}
	if err := s.testLink(r, c.user.ID, l); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleWebPreferLink has messages to the person try one of their links first.
func (s *Server) handleWebPreferLink(w http.ResponseWriter, r *http.Request, c webCaller) {
	l, ok := s.ownLink(w, r, c)
	if !ok {
		return
	}
	if l.Verified == 0 {
		writeError(w, http.StatusConflict, "refused", "open its test message first")
		return
	}
	if err := s.store.exec(`UPDATE links SET preferred = (id = ?) WHERE org = ? AND user_id = ?`, l.ID, l.org, c.user.ID); err != nil {
		storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleWebRemoveLink(w http.ResponseWriter, r *http.Request, c webCaller) {
	l, ok := s.ownLink(w, r, c)
	if !ok {
		return
	}
	if err := s.store.exec(`DELETE FROM links WHERE org = ? AND user_id = ? AND id = ?`, l.org, c.user.ID, l.ID); err != nil {
		storeError(w, err)
		return
	}
	s.record(r, l.org, Event{Event: evChanged, Actor: c.user.Name, Target: "how they are notified", Detail: "removed " + l.Label})
	w.WriteHeader(http.StatusNoContent)
}

// handleWebReached verifies the link whose test message the person signed in opened.
func (s *Server) handleWebReached(w http.ResponseWriter, r *http.Request, c webCaller) {
	l, err := s.store.verifyLink(r.PathValue("token"), c.user.ID)
	if err != nil {
		storeError(w, err)
		return
	}
	s.record(r, l.org, Event{Event: evChanged, Actor: c.user.Name, Target: "how they are notified", Detail: "added " + l.Label})
	writeJSON(w, http.StatusOK, map[string]string{"org": l.org, "channel": l.Channel, "label": l.Label})
}
