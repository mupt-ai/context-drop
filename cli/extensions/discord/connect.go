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

	"contextdrop.dev/context-drop/extension"
)

func (e *Ext) redirect() string { return strings.TrimRight(e.host.PublicURL(), "/") + callback }

func (e *Ext) ConnectURL(org, state string) (string, bool) {
	st, err := e.get(org)
	if err != nil || st.Guild != "" || state == "" || e.host.PublicURL() == "" {
		return "", false
	}
	q := url.Values{
		"client_id": {e.app}, "redirect_uri": {e.redirect()}, "response_type": {"code"}, "state": {state},
		"scope": {"bot"}, "permissions": {"68608"}, // View Channel, Send Messages, Read Message History
	}
	return "https://discord.com/oauth2/authorize?" + q.Encode(), true
}

// request keeps provider bodies (including OAuth tokens) out of errors and logs.
func (e *Ext) request(ctx context.Context, method, path string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, e.api+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "DiscordBot (https://contextdrop.dev, 1.0)")
	if path == "/oauth2/token" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req.Header.Set("Authorization", "Bot "+e.token)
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
	form := url.Values{"client_id": {e.app}, "client_secret": {e.secret}, "code": {code},
		"grant_type": {"authorization_code"}, "redirect_uri": {e.redirect()}}
	var grant struct{ Guild struct{ ID, Name string } }
	if err := e.request(r.Context(), http.MethodPost, "/oauth2/token", strings.NewReader(form.Encode()), &grant); err != nil {
		return err
	}
	g := grant.Guild
	if !id(g.ID) {
		return errors.New("Discord did not confirm the server installation")
	}
	var st install
	err := e.host.Update(r.Context(), Name, org, &st, func() error {
		if st.Guild != "" {
			return errors.New("disconnect Discord before installing again")
		}
		st = install{Guild: g.ID, Name: g.Name, By: by, Since: time.Now().UTC()}
		return nil
	})
	if err != nil {
		return err
	}
	e.host.Connection(r, org, by, "Discord", g.Name, true)
	return nil
}

func (e *Ext) Summary(_ context.Context, org string) extension.Summary {
	s := extension.Summary{Title: "Discord", Docs: "discord", FrontPicker: true}
	st, err := e.get(org)
	if err != nil {
		s.Detail = "Could not read the Discord connection."
		return s
	}
	if st.Guild == "" {
		s.Connect = true
		return s
	}
	s.Connected, s.Detail, s.Since, s.By = true, st.Name+" ("+st.Guild+")", st.Since, st.By
	if !st.enabled() {
		s.Detail += " · messaging off until access is set"
	}
	s.FormTitle = "Discord access"
	s.FormNote = "Enter comma-separated IDs from Discord Developer Mode. Clear either list to pause messaging. These users can prompt agents. Everyone in these channels can see their responses. Allow message_discord on the front agent."
	s.FormRefreshes = true
	s.Form = []extension.Field{
		{Name: "channels", Label: "Text channel IDs", Optional: true, Value: strings.Join(st.Channels, ", ")},
		{Name: "users", Label: "Trusted user IDs", Optional: true, Value: strings.Join(st.Users, ", ")},
	}
	return s
}

func parseIDs(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	ids := strings.Split(raw, ",")
	for i, v := range ids {
		ids[i] = strings.TrimSpace(v)
		if !id(ids[i]) {
			return nil, extension.Errorf("bad_request", "enter comma-separated numeric IDs")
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
	if st.Guild == "" || !e.ownsGuild(org, st.Guild) {
		return extension.Errorf("forbidden", "connect a Discord server first")
	}
	// Revocation must work even when Discord is unavailable.
	if len(channels) > 0 && !slices.Equal(channels, st.Channels) {
		if err := e.checkChannels(ctx, st.Guild, channels); err != nil {
			return err
		}
	}
	var cur install
	err = e.host.Update(ctx, Name, org, &cur, func() error {
		if !cur.Since.Equal(st.Since) || cur.Guild != st.Guild {
			return extension.Errorf("refused", "the Discord connection changed, refresh and try again")
		}
		cur.Channels, cur.Users = channels, users
		cur.Routes = slices.DeleteFunc(cur.Routes, func(r route) bool { return !cur.enabled() || !slices.Contains(channels, r.Channel) })
		return nil
	})
	if err == nil {
		e.host.Changed(nil, org, by, "Discord access")
	}
	return err
}

func (e *Ext) checkChannels(ctx context.Context, guild string, channels []string) error {
	// Query the installed guild, never an arbitrary channel via the shared bot.
	type channel struct {
		ID   string
		Type int
	}
	var list []channel
	if err := e.request(ctx, http.MethodGet, "/guilds/"+guild+"/channels", nil, &list); err != nil {
		return err
	}
	for _, ch := range channels {
		if !slices.ContainsFunc(list, func(c channel) bool {
			return c.ID == ch && c.Type == 0
		}) {
			return extension.Errorf("bad_request", "%s is not a text channel in the connected server", ch)
		}
	}
	return nil
}

func (e *Ext) Disconnect(ctx context.Context, org string) (bool, error) {
	var st install
	var connected bool
	err := e.host.Update(ctx, Name, org, &st, func() error {
		connected = st.Guild != ""
		st = install{}
		return nil
	})
	return connected && err == nil, err
}
