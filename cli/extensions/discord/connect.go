package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

func (e *Ext) redirect() string { return strings.TrimRight(e.host.PublicURL(), "/") + callback }

func (e *Ext) ConnectURL(org, state string) (string, bool) {
	if state == "" || e.host.PublicURL() == "" {
		return "", false
	}
	q := url.Values{
		"client_id": {e.app}, "redirect_uri": {e.redirect()}, "response_type": {"code"}, "state": {state},
		"scope": {"bot"}, "permissions": {"274877975552"}, // View Channel, Send Messages, Read Message History, Send Messages in Threads
	}
	return "https://discord.com/oauth2/authorize?" + q.Encode(), true
}

// request keeps provider bodies (including OAuth tokens) out of errors and logs.
func (e *Ext) request(ctx context.Context, method, path string, body io.Reader, out any) error {
	return e.do(ctx, method, path, body, out, "Bot "+e.token)
}

func (e *Ext) do(ctx context.Context, method, path string, body io.Reader, out any, authorization string) error {
	req, err := http.NewRequestWithContext(ctx, method, e.api+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "DiscordBot (https://contextdrop.dev, 1.0)")
	if path == "/oauth2/token" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req.Header.Set("Authorization", authorization)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	client := http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("Discord request failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("Discord returned HTTP %d", res.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out) != nil {
		return errors.New("invalid response from Discord")
	}
	return nil
}

func (e *Ext) FinishConnect(r *http.Request, org, by, code string) error {
	// The console checked state, browser and owner. Only the guild in the code
	// exchange proves the installation. The callback's guild_id is a hint.
	var grant struct{ Guild struct{ ID, Name string } }
	if err := e.exchange(r.Context(), code, &grant); err != nil {
		return err
	}
	g := grant.Guild
	if !id(g.ID) {
		return errors.New("Discord did not confirm the server installation")
	}
	err := e.changeBindings(r.Context(), org, g.ID, func(st *state) error {
		if st.guild(g.ID) != nil {
			return errors.New("this Discord server is already connected")
		}
		st.Guilds = append(st.Guilds, install{Guild: g.ID, Name: g.Name, By: by, Since: time.Now().UTC()})
		return nil
	})
	if err != nil {
		return err
	}
	e.host.Connection(r, org, by, "Discord", g.Name, true)
	return nil
}

func (e *Ext) Summary(_ context.Context, org string) extensionapi.Summary {
	s := extensionapi.Summary{Title: "Discord", Docs: "discord", FrontPicker: true}
	st, err := e.get(org)
	if err != nil {
		s.Detail = "Could not read the Discord connection."
		return s
	}
	s.Connect = true
	if len(st.Guilds) == 0 {
		return s
	}
	s.Connected, s.Since, s.By = true, st.Guilds[0].Since, st.Guilds[0].By
	s.Link, s.LinkText = "/discord/manage?org="+url.QueryEscape(org), "Manage access"
	s.ConnectLabel, s.Setup, s.SetupNote = "Add server", "cdrop discord status", "Connect another trusted Discord server."
	var details []string
	for _, g := range st.Guilds {
		line := g.Name + " (" + g.Guild + ")"
		if !g.enabled() {
			line += " · messaging off"
		} else {
			line += " · channels " + strings.Join(g.Channels, ", ") + fmt.Sprintf(" · %d trusted users", len(g.Users))
			for _, p := range g.Grants {
				line += " · " + p.Agent + " (" + p.App + ") in " + strings.Join(p.Channels, ", ")
			}
		}
		details = append(details, line)
	}
	for _, b := range st.Bots {
		if b.Active {
			continue
		}
		next := "awaiting grant"
		if b.Owner != "" && b.User == "" {
			next = "awaiting owner link"
		}
		details = append(details, b.Name+" ("+b.App+") · "+next)
	}
	s.Detail = strings.Join(details, " | ")
	s.FormTitle = "Discord access"
	s.FormNote = "Set both lists for a server first. Then repeat with agent:FULL_ID, a bot ID or front and a subset of those lists. Saving replaces that policy. Use none for both lists to pause the server. Revoke removes the named bot grant or the entire server policy."
	s.FormRefreshes = true
	s.Form = []extensionapi.Field{
		{Name: "guild", Label: "Server ID"},
		{Name: "bot", Label: "server, front, agent:FULL_ID or dedicated bot ID", Value: "server"},
		{Name: "channels", Label: "Text channel or public thread IDs, comma-separated"},
		{Name: "users", Label: "Trusted user IDs, comma-separated"},
		{Name: "action", Label: "save or revoke", Value: "save"},
	}
	return s
}

func parseIDs(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "none" {
		return nil, nil
	}
	ids := strings.Split(raw, ",")
	for i, v := range ids {
		ids[i] = strings.TrimSpace(v)
		if !id(ids[i]) {
			return nil, extensionapi.Errorf("bad_request", "enter comma-separated numeric IDs")
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func (e *Ext) SetupForm(ctx context.Context, org, by string, values map[string]string) error {
	channels, err := parseIDs(values["channels"])
	if err != nil {
		return err
	}
	users, err := parseIDs(values["users"])
	if err != nil {
		return err
	}
	st, err := e.get(org)
	if err != nil {
		return err
	}
	guild, app := values["guild"], values["bot"]
	if app == "server" {
		app = ""
	}
	g := st.guild(guild)
	if g == nil || !e.ownsGuild(org, guild) {
		return extensionapi.Errorf("forbidden", "choose an installed Discord server")
	}
	revoke := values["action"] == "revoke"
	if values["action"] != "" && values["action"] != "save" && !revoke {
		return extensionapi.Errorf("bad_request", "use save or revoke")
	}
	if version := values["version"]; version != "" && version != g.version() {
		return extensionapi.Errorf("refused", "Discord access changed, refresh and try again")
	}
	key := app
	fixed, pin := strings.CutPrefix(app, "agent:")
	front := app == "front"
	if front || pin {
		app = e.app
	} else if app != "" && (!id(app) || app == e.app) {
		return extensionapi.Errorf("bad_request", "choose a dedicated bot ID or front")
	}
	var p grant
	var link string
	switch {
	case revoke:
		// Revocation never depends on provider availability.
		if app != "" && !slices.ContainsFunc(g.Grants, func(p grant) bool { return p.key(e.app) == key }) {
			return extensionapi.Errorf("bad_request", "that bot has no grant on this server")
		}
	case app == "":
		if len(users) > 0 && !subset(channels, g.Channels) {
			if err := e.checkChannels(ctx, guild, channels); err != nil {
				return err
			}
		} else if len(users) == 0 && !subset(channels, g.Channels) {
			return extensionapi.Errorf("bad_request", "set both lists to add channels")
		}
	default:
		if len(channels) == 0 || len(users) == 0 || !subset(channels, g.Channels) || !subset(users, g.Users) {
			return extensionapi.Errorf("bad_request", "give the bot channels and users within the server policy")
		}
		p = grant{App: app, Channels: channels, Users: users, Fixed: pin}
		if pin || front {
			p.Agent = fixed
			if front {
				p.Agent, _ = e.host.Front(org, extensionapi.Sender{Channel: channels[0]})
				if expected := values["front_agent"]; expected != "" && expected != p.Agent {
					return extensionapi.Errorf("refused", "the org default changed, refresh and review who should answer")
				}
				if p.Agent == "" {
					return extensionapi.Errorf("bad_request", "choose an org default before assigning it")
				}
			}
			if err := e.checkSharedAgent(org, &st, p.Agent); err != nil {
				return err
			}
		} else {
			b := st.byApp(app)
			if b == nil {
				return extensionapi.Errorf("bad_request", "add the agent bot in Messaging first")
			}
			bot := e.bot(org, b.Agent)
			if bot == nil || bot.app != app || !bot.current(b) {
				return extensionapi.Errorf("refused", "agent bot unavailable or personal owner not linked")
			}
			if b.Owner == "" {
				machine, _, _ := strings.Cut(b.Agent, "/")
				if err := e.checkOrgAudience(org, machine, "discord"); err != nil {
					return err
				}
			} else if !slices.Contains(users, b.User) {
				return extensionapi.Errorf("bad_request", "include the linked owner in this grant")
			}
			if err := bot.checkChannels(ctx, guild, channels); err != nil {
				return err
			}
			p.Agent, link = b.Agent, b.Link
		}
	}
	if !revoke && (pin || front) {
		for _, other := range g.Grants {
			if other.App == app && other.key(e.app) != key && slices.ContainsFunc(channels, func(ch string) bool { return slices.Contains(other.Channels, ch) }) {
				return extensionapi.Errorf("bad_request", "a shared bot already answers in this channel, remove that channel from its grant first")
			}
		}
	}
	err = e.changeBindings(ctx, org, "", func(cur *state) error {
		now := cur.guild(guild)
		changed := extensionapi.Errorf("refused", "Discord access changed, refresh and try again")
		if now == nil || !now.Since.Equal(g.Since) || now.Revision != g.Revision {
			return changed
		}
		// A repeated save must not break pending native replies or
		// invalidate a post that is still waiting on Discord.
		if !revoke {
			if app == "" && slices.Equal(now.Channels, channels) && slices.Equal(now.Users, users) {
				return nil
			}
			if app != "" && slices.ContainsFunc(now.Grants, func(old grant) bool {
				return old.key(e.app) == key && old.Agent == p.Agent && slices.Equal(old.Channels, p.Channels) && slices.Equal(old.Users, p.Users)
			}) {
				return nil
			}
		}
		now.Revision++
		switch {
		case app == "" && revoke:
			cur.Guilds = slices.DeleteFunc(cur.Guilds, func(v install) bool { return v.Guild == guild })
		case app == "":
			now.Channels, now.Users = channels, users
			now.Requests = slices.DeleteFunc(now.Requests, func(v nomination) bool { return slices.Contains(users, v.ID) || time.Since(v.At) > 24*time.Hour })
			now.Grants = slices.DeleteFunc(now.Grants, func(p grant) bool { return !subset(p.Channels, channels) || !subset(p.Users, users) })
			now.Routes = nil
		default:
			now.drop(e.app, key)
			if !revoke {
				if !subset(channels, now.Channels) || !subset(users, now.Users) {
					return changed
				}
				if front || pin {
					if cur.bound(p.Agent) != nil {
						return changed
					}
				} else if b := cur.byApp(app); b == nil || b.Link != link || b.Agent != p.Agent {
					return changed
				}
				now.Grants = append(now.Grants, p)
			}
		}
		cur.prune()
		return nil
	})
	if err == nil {
		e.host.Changed(nil, org, by, "Discord access")
	}
	return err
}

func (e *Ext) checkChannels(ctx context.Context, guild string, channels []string) error {
	// Query the installed guild, never an arbitrary channel via the shared bot.
	list, err := e.places(ctx, guild, false)
	if err != nil {
		return err
	}
	var threads []place
	for _, ch := range channels {
		match := func(c place) bool { return c.ID == ch }
		if slices.ContainsFunc(list, match) {
			continue
		}
		if threads == nil {
			threads, err = e.places(ctx, guild, true)
			if err != nil {
				return err
			}
		}
		if !slices.ContainsFunc(threads, match) {
			return extensionapi.Errorf("bad_request", "%s is not a text channel or open public thread in this server", ch)
		}
	}
	return nil
}

func (e *Ext) Disconnect(ctx context.Context, org string) (bool, error) {
	var connected bool
	err := e.changeBindings(ctx, org, "", func(st *state) error {
		connected = len(st.Guilds) > 0
		st.Guilds, st.Bots = nil, nil
		return nil
	})
	return connected && err == nil, err
}

func subset(ids, allowed []string) bool {
	for _, id := range ids {
		if !slices.Contains(allowed, id) {
			return false
		}
	}
	return true
}

func (g *install) drop(app, key string) {
	for _, p := range g.Grants {
		if p.key(app) == key {
			g.Routes = slices.DeleteFunc(g.Routes, func(r route) bool {
				return r.App == p.App && r.Agent == p.Agent && slices.Contains(p.Channels, r.Channel)
			})
		}
	}
	g.Grants = slices.DeleteFunc(g.Grants, func(p grant) bool { return p.key(app) == key })
}

func (e *Ext) exchange(ctx context.Context, code string, out any) error {
	form := url.Values{"client_id": {e.app}, "client_secret": {e.secret}, "code": {code},
		"grant_type": {"authorization_code"}, "redirect_uri": {e.redirect()}}
	return e.request(ctx, http.MethodPost, "/oauth2/token", strings.NewReader(form.Encode()), out)
}
