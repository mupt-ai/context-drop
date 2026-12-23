package discord

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

// A grant either follows the approved org front, addresses a dedicated
// application or pins a specific agent to the shared app in these channels.
// A denied pin must never silently dispatch to the front.
func (e *Ext) sharedAgent(org string, g *install, ch string) string {
	for _, p := range g.Grants {
		if p.Fixed && p.App == e.app && slices.Contains(p.Channels, ch) {
			return p.Agent
		}
	}
	agent, _ := e.host.Front(org, extensionapi.Sender{Channel: ch})
	return agent
}

func (p grant) key(app string) string {
	if p.App != app {
		return p.App
	}
	if p.Fixed {
		return "agent:" + p.Agent
	}
	return "front"
}

func (e *Ext) checkSharedAgent(org string, st *state, agent string) error {
	machine, _, ok := strings.Cut(agent, "/")
	if !ok || machine == "" || e.bot(org, agent) != nil || st.bound(agent) != nil {
		return extensionapi.Errorf("bad_request", "choose a hire without a dedicated bot")
	}
	full, _, err := e.identity(org, machine)
	if err != nil || full != agent {
		return extensionapi.Errorf("bad_request", "refresh and choose a current hire")
	}
	return e.checkOrgAudience(org, machine, "discord")
}

// Return places only inside the claimed guild. A forum is a container,
// so grant an individual open post, never its siblings or parent.
type place struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Type   int    `json:"type"`
	Parent string `json:"parent_id,omitempty"`
}

func (e *Ext) places(ctx context.Context, guild string, threads bool) ([]place, error) {
	var list []place
	if threads {
		var active struct {
			Threads []place `json:"threads"`
		}
		if err := e.request(ctx, http.MethodGet, "/guilds/"+guild+"/threads/active", nil, &active); err != nil {
			return nil, err
		}
		list = active.Threads
	} else if err := e.request(ctx, http.MethodGet, "/guilds/"+guild+"/channels", nil, &list); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list, func(c place) bool {
		if threads {
			return !id(c.ID) || c.Type != 11 || !id(c.Parent)
		}
		return !id(c.ID) || c.Type != 0
	}), nil
}

// An explicit mention can nominate the sender for the owner's picker.
// It confers no privileges. Keep only their ID, username and request time.
type nomination struct {
	ID   string    `json:"id"`
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

func (e *Ext) nominate(ctx context.Context, org string, g *install, m message) {
	var st state
	err := e.host.Update(ctx, Name, org, &st, func() error {
		cur := st.guild(g.Guild)
		if cur == nil || !cur.Since.Equal(g.Since) || slices.Contains(cur.Users, m.Author.ID) {
			return nil
		}
		now := time.Now().UTC()
		// Deduplicate in the same transaction as the write. Gateway retries
		// can recover a failed save, but cannot extend a request's lifetime.
		cur.Requests = slices.DeleteFunc(cur.Requests, func(v nomination) bool { return now.Sub(v.At) > 24*time.Hour })
		if slices.ContainsFunc(cur.Requests, func(v nomination) bool { return v.ID == m.Author.ID }) {
			return nil
		}
		cur.Requests = append(cur.Requests, nomination{ID: m.Author.ID, Name: m.Author.Username, At: now})
		if n := len(cur.Requests); n > 32 {
			cur.Requests = cur.Requests[n-32:]
		}
		return nil
	})
	if err != nil {
		e.host.Log().Warn("could not save Discord access request", "org", org)
	}
}

func (g *install) version() string {
	return strconv.FormatInt(g.Since.UnixNano(), 10) + "." + strconv.FormatUint(g.Revision, 10)
}

// The public extension contract already authenticates browser requests.
// Explicit projections keep credentials, OAuth state, DM IDs and reply
// addresses out of the owner console. Mutations all use SetupForm.
type accessGrant struct {
	Bot      string   `json:"bot"`
	Agent    string   `json:"agent"`
	App      string   `json:"app"`
	Channels []string `json:"channels"`
	Users    []string `json:"users"`
}
type accessServer struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	Version  string        `json:"version"`
	Channels []string      `json:"channels"`
	Users    []string      `json:"users"`
	Grants   []accessGrant `json:"grants"`
	Requests []nomination  `json:"requests"`
}
type accessBot struct {
	App      string `json:"app"`
	Agent    string `json:"agent"`
	Personal bool   `json:"personal"`
	Linked   bool   `json:"linked"`
}
type accessView struct {
	App     string         `json:"app"`
	Servers []accessServer `json:"servers"`
	Bots    []accessBot    `json:"bots"`
}

func (e *Ext) access(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	w.Header().Set("Cache-Control", "no-store")
	if !c.Owner || c.UserID == "" {
		extensionapi.WriteError(w, 403, "forbidden", "only an org owner can manage Discord")
		return
	}
	st, err := e.get(c.Org)
	if err != nil {
		extensionapi.WriteError(w, 503, "unavailable", "Discord settings unavailable")
		return
	}
	if guild := r.PathValue("guild"); guild != "" {
		if !id(guild) || st.guild(guild) == nil || !e.ownsGuild(c.Org, guild) {
			extensionapi.WriteError(w, 404, "not_found", "server not connected")
			return
		}
		list, err := e.places(r.Context(), guild, r.URL.Query().Get("threads") == "1")
		if err != nil {
			extensionapi.WriteError(w, 502, "unavailable", "check the bot installation and channel permissions")
			return
		}
		extensionapi.WriteJSON(w, 200, list)
		return
	}
	view := accessView{App: e.app}
	for _, g := range st.Guilds {
		if !e.ownsGuild(c.Org, g.Guild) {
			continue
		}
		item := accessServer{ID: g.Guild, Name: g.Name, Version: g.version(), Channels: g.Channels, Users: g.Users}
		for _, p := range g.Grants {
			item.Grants = append(item.Grants, accessGrant{p.key(e.app), p.Agent, p.App, p.Channels, p.Users})
		}
		for _, v := range g.Requests {
			if time.Since(v.At) <= 24*time.Hour && !slices.Contains(g.Users, v.ID) {
				item.Requests = append(item.Requests, v)
			}
		}
		view.Servers = append(view.Servers, item)
	}
	for _, b := range st.Bots {
		view.Bots = append(view.Bots, accessBot{b.App, b.Agent, b.Owner != "", b.User != ""})
	}
	extensionapi.WriteJSON(w, 200, view)
}
