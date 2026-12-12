package discord

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/extension"
)

var _ extension.Source = (*Ext)(nil)
var _ extension.ItemConnecter = (*Ext)(nil)

// Link rotates on link, removal and loss of the last grant, invalidating
// outstanding OAuth returns. Owner is the org account, User the Discord ID.
type binding struct {
	App, Agent, Name, Owner, User, Link string
	Active                              bool
	DMs                                 []route
}

func (s *state) byApp(app string) *binding {
	for i := range s.Bots {
		if s.Bots[i].App == app {
			return &s.Bots[i]
		}
	}
	return nil
}

func (s *state) bound(agent string) *binding {
	for i := range s.Bots {
		if s.Bots[i].Agent == agent {
			return &s.Bots[i]
		}
	}
	return nil
}

func (s *state) prune() {
	if len(s.Guilds) == 0 {
		s.Bots = nil
		return
	}
	for i := range s.Bots {
		b := &s.Bots[i]
		active := slices.ContainsFunc(s.Guilds, func(g install) bool {
			return slices.ContainsFunc(g.Grants, func(p grant) bool { return p.App == b.App && p.Agent == b.Agent })
		})
		if !active && b.Active {
			b.DMs, b.User, b.Link = nil, "", rand.Text()
		}
		b.Active = active
	}
}

func (e *Ext) bot(org, agent string) *Ext {
	for _, b := range e.bots {
		if b.org == org && b.agent == agent {
			return b
		}
	}
	return nil
}

func (e *Ext) identity(org, machine string) (string, string, error) {
	h, ok := e.host.(extension.AgentIdentities)
	if !ok {
		return "", "", errors.New("agent identity unavailable")
	}
	return h.AgentIdentity(org, machine)
}

func (e *Ext) current(b *binding) bool {
	if b == nil || b.Agent != e.agent || b.App != e.app {
		return false
	}
	machine, _, _ := strings.Cut(b.Agent, "/")
	agent, owner, err := e.identity(e.org, machine)
	return err == nil && agent == b.Agent && b.Owner == owner && (owner == "" || id(b.User)) && e.ownsGuild(e.org, "app/"+b.App)
}

// Verify each process's configured credential before posting, including
// after rotation. A failed check can be retried without a restart.
func (e *Ext) verify(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.verified {
		return nil
	}
	var u user
	if err := e.request(ctx, http.MethodGet, "/users/@me", nil, &u); err != nil {
		return err
	}
	if !u.Bot || u.ID != e.app {
		return errors.New("Discord bot token does not match its app")
	}
	e.verified = true
	return nil
}

func (*Ext) ExplicitOnly() bool { return true }

func (e *Ext) Places(_ context.Context, org string, names []string) ([]string, error) {
	st, err := e.get(org)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, name := range names {
		ch, ok := strings.CutPrefix(name, prefix)
		g := st.channel(ch)
		if !ok || g == nil || !g.enabled() || !e.ownsGuild(org, g.Guild) {
			return nil, extension.Errorf("bad_request", "use an approved discord:CHANNEL_ID")
		}
		ids = append(ids, ch)
	}
	return ids, nil
}

func invite(app string) string {
	return "https://discord.com/oauth2/authorize?client_id=" + app + "&scope=bot&permissions=68608"
}

func (e *Ext) Apps(_ context.Context, org, agent string) extension.AgentSource {
	out := extension.AgentSource{Title: "Discord", OverhearOff: "Explicit mentions and replies only."}
	st, err := e.get(org)
	if err != nil || len(st.Guilds) == 0 {
		return out
	}
	out.Connected = true
	bot := e.bot(org, agent)
	b := st.bound(agent)
	if b == nil {
		out.Ready = bot != nil
		return out
	}
	a := extension.App{Name: b.Name, RemovalNote: "Remove its grants, account link and reply addresses. Uninstall the bot separately at the provider."}
	if bot != nil && bot.app == b.App {
		a.InstallURL = invite(b.App)
		a.InstallMore = true
		a.Installed = b.Active
		if b.Owner != "" && b.User == "" {
			a.ConnectItem = b.Name + "." + b.Link
			a.ConnectLabel = "Link my Discord account"
		}
	}
	out.Apps = []extension.App{a}
	return out
}

func (e *Ext) AddApp(ctx context.Context, org, by, agent, name string) (extension.App, error) {
	bot := e.bot(org, agent)
	machine, _, _ := strings.Cut(agent, "/")
	full, owner, err := e.identity(org, machine)
	if err != nil || full != agent || bot == nil {
		return extension.App{}, extension.Errorf("forbidden", "no Discord application configured for this agent")
	}
	if err := bot.verify(ctx); err != nil {
		return extension.App{}, err
	}
	var st state
	err = e.host.Update(ctx, Name, org, &st, func() error {
		if len(st.Guilds) == 0 || st.byApp(bot.app) != nil || st.bound(agent) != nil {
			return extension.Errorf("refused", "connect a server and choose an unused bot")
		}
		st.Bots = append(st.Bots, binding{App: bot.app, Agent: agent, Name: name, Owner: owner, Link: rand.Text()})
		st.forgetAgent(agent)
		return nil
	})
	if err != nil {
		return extension.App{}, err
	}
	return extension.App{Name: name, InstallURL: invite(bot.app)}, nil
}

func (e *Ext) RemoveApps(ctx context.Context, org, agent string) error {
	return e.RemoveApp(ctx, org, agent, "")
}
func (e *Ext) RemoveApp(ctx context.Context, org, agent, name string) error {
	var st state
	return e.host.Update(ctx, Name, org, &st, func() error {
		if name != "" {
			if b := st.bound(agent); b == nil || b.Name != name {
				return extension.Errorf("not_found", "unknown Discord application")
			}
		}
		st.Bots = slices.DeleteFunc(st.Bots, func(b binding) bool { return b.Agent == agent })
		st.forgetAgent(agent)
		return nil
	})
}

// The host checks membership, browser and OAuth state. Check the current
// personal owner at both ends, including after agent deletion/recreation.
func (e *Ext) linkable(c extension.WebCaller, item string) *binding {
	st, err := e.get(c.Org)
	if err != nil || c.UserID == "" {
		return nil
	}
	for i := range st.Bots {
		b := &st.Bots[i]
		if b.Name+"."+b.Link != item || b.Owner != c.UserID || b.User != "" {
			continue
		}
		machine, _, _ := strings.Cut(b.Agent, "/")
		agent, owner, err := e.identity(c.Org, machine)
		if bot := e.bot(c.Org, b.Agent); err == nil && agent == b.Agent && owner == b.Owner && bot != nil && bot.app == b.App {
			return b
		}
	}
	return nil
}

func (e *Ext) ConnectItem(_ context.Context, c extension.WebCaller, item, state string) (string, error) {
	if e.linkable(c, item) == nil || state == "" {
		return "", extension.Errorf("forbidden", "only the personal agent owner may link this account")
	}
	q := url.Values{"client_id": {e.app}, "response_type": {"code"}, "redirect_uri": {e.redirect()}, "scope": {"identify"}, "state": {state}}
	return "https://discord.com/oauth2/authorize?" + q.Encode(), nil
}

func (e *Ext) ItemPage(item string) string {
	name, _, _ := strings.Cut(item, ".")
	return "persistent/" + url.PathEscape(name) + "/messaging"
}

func (e *Ext) FinishItem(r *http.Request, c extension.WebCaller, item, nonce, code string) string {
	b := e.linkable(c, item)
	if b == nil {
		return extension.ItemForbidden
	}
	var grant struct {
		Token string `json:"access_token"`
	}
	if err := e.exchange(r.Context(), code, &grant); err != nil || grant.Token == "" {
		return extension.ItemFailed
	}
	var u user
	if err := e.do(r.Context(), http.MethodGet, "/users/@me", nil, &u, "Bearer "+grant.Token); err != nil || !id(u.ID) || u.Bot || u.System {
		return extension.ItemFailed
	}
	var st state
	if err := e.host.Update(r.Context(), Name, c.Org, &st, func() error {
		cur := st.byApp(b.App)
		if cur == nil || cur.Link != b.Link || cur.Owner != c.UserID || cur.Agent != b.Agent {
			return errors.New("stale Discord link")
		}
		cur.User, cur.Link = u.ID, rand.Text()
		return nil
	}); err != nil {
		return extension.ItemExpired
	}
	return ""
}

func (s *state) forgetAgent(agent string) {
	for i := range s.Guilds {
		g := &s.Guilds[i]
		before := len(g.Grants)
		g.Grants = slices.DeleteFunc(g.Grants, func(p grant) bool { return p.Agent == agent })
		g.Routes = slices.DeleteFunc(g.Routes, func(r route) bool { return r.Agent == agent })
		if len(g.Grants) != before {
			g.Revision++
		}
	}
}
