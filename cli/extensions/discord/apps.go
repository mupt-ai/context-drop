package discord

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
)

var _ extensionapi.Source = (*Ext)(nil)
var _ extensionapi.AppRenamer = (*Ext)(nil)
var _ extensionapi.ItemConnecter = (*Ext)(nil)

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
	agent, err := e.host.Address(org, machine)
	if err != nil {
		return "", "", err
	}
	if agent == machine {
		return "", "", nil
	}
	if !strings.HasPrefix(agent, machine+"/") || !e.host.AsApp(org, agent) {
		return "", "", errors.New("agent unavailable")
	}
	bot := e.bot(org, agent)
	if bot == nil && e.agent == agent && e.org == org {
		bot = e
	}
	if bot == nil || bot.ownerMachine == "" {
		return agent, "", nil
	}
	owner, _ := e.host.Person(org, bot.ownerMachine)
	if owner == "" || !e.host.Owns(org, owner, bot.ownerMachine) {
		return "", "", errors.New("owner machine unavailable")
	}
	// The routing API must distinguish the owner's machine from an
	// unlinked person. Never infer ownership from a display name.
	r := extensionapi.Reach{Kind: Name, Tool: postTool, User: "discord"}
	if e.host.MayReach(org, machine, r) == nil {
		return "", "", errors.New("a private bot requires owner-only access")
	}
	r.UserMachine = bot.ownerMachine
	if err := e.host.MayReach(org, machine, r); err != nil {
		return "", "", err
	}
	return agent, owner, nil
}

func (e *Ext) current(b *binding) bool {
	ok, _ := e.checkBinding(b)
	return ok
}

// Distinguish a changed binding from a failed lookup. Delivery requires a
// positive match, while the Gateway can wait out a transient read error.
func (e *Ext) checkBinding(b *binding) (bool, error) {
	if b == nil || b.Agent != e.agent || b.App != e.app {
		return false, nil
	}
	machine, _, _ := strings.Cut(b.Agent, "/")
	agent, owner, err := e.identity(e.org, machine)
	if err != nil || agent != b.Agent || owner != b.Owner || (owner != "" && !id(b.User)) {
		return false, err
	}
	org, ok, err := e.host.Owner(Name, "app/"+b.App)
	return err == nil && ok && org == e.org, err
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

func (e *Ext) Places(ctx context.Context, org string, names []string) ([]string, error) {
	// The host sends its first registered source the entire list. Resolve
	// Discord entries locally and give only the remaining names to the
	// previous default source, keeping the caller's order.
	ids := make([]string, len(names))
	var other []string
	var st *state
	for i, name := range names {
		ch, ok := strings.CutPrefix(name, prefix)
		if !ok {
			other = append(other, name)
			continue
		}
		if st == nil {
			data, err := e.get(org)
			if err != nil {
				return nil, err
			}
			st = &data
		}
		g := st.channel(ch)
		if g == nil || !g.enabled() || !e.ownsGuild(org, g.Guild) {
			return nil, extensionapi.Errorf("bad_request", "use an approved discord:CHANNEL_ID")
		}
		ids[i] = ch
	}
	if len(other) == 0 {
		return ids, nil
	}
	for _, src := range e.host.Sources(ctx, org, "") {
		if src.Kind == Name {
			continue
		}
		resolved, err := e.host.Places(ctx, src.Kind, org, other)
		if err != nil {
			return nil, err
		}
		if len(resolved) != len(other) {
			return nil, extensionapi.Errorf("bad_request", "could not resolve all channels on %s", src.Title)
		}
		for i, id := range ids {
			if id == "" {
				ids[i], resolved = resolved[0], resolved[1:]
			}
		}
		return ids, nil
	}
	return nil, extensionapi.Errorf("bad_request", "use an approved discord:CHANNEL_ID")
}

func invite(app string) string {
	return "https://discord.com/oauth2/authorize?client_id=" + app + "&scope=bot&permissions=274877975552"
}

func (e *Ext) Apps(_ context.Context, org, agent string) extensionapi.AgentSource {
	out := extensionapi.AgentSource{Title: "Discord", OverhearOff: "Explicit mentions and replies only."}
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
	a := extensionapi.App{Name: b.Name}
	if bot != nil && bot.app == b.App {
		a.InstallURL = invite(b.App)
		a.Installed = b.Active
		if b.Owner != "" && b.User == "" {
			a.InstallURL = "/discord/link?" + url.Values{"org": {org}, "item": {b.Name + "." + b.Link}}.Encode()
		}
	}
	out.Apps = []extensionapi.App{a}
	return out
}

func (e *Ext) AddApp(ctx context.Context, org, by, agent, name string) (extensionapi.App, error) {
	bot := e.bot(org, agent)
	machine, _, _ := strings.Cut(agent, "/")
	full, owner, err := e.identity(org, machine)
	if err != nil {
		return extensionapi.App{}, extensionapi.Errorf("forbidden", "Discord agent: %v", err)
	}
	if full != agent || bot == nil {
		return extensionapi.App{}, extensionapi.Errorf("forbidden", "no Discord application configured for this agent")
	}
	// An unlinked account can never prompt an owner-only agent. Reject a
	// missing owner machine before persisting a bot with no linking action.
	if owner == "" {
		if err := e.checkOrgAudience(org, machine, "discord"); err != nil {
			return extensionapi.App{}, err
		}
	}
	if err := bot.verify(ctx); err != nil {
		return extensionapi.App{}, err
	}
	err = e.changeBindings(ctx, org, "app/"+bot.app, func(st *state) error {
		if len(st.Guilds) == 0 || st.byApp(bot.app) != nil || st.bound(agent) != nil {
			return extensionapi.Errorf("refused", "connect a server and choose an unused bot")
		}
		st.Bots = append(st.Bots, binding{App: bot.app, Agent: agent, Name: name, Owner: owner, Link: rand.Text()})
		st.forgetAgent(agent)
		return nil
	})
	if err != nil {
		return extensionapi.App{}, err
	}
	return extensionapi.App{Name: name, InstallURL: invite(bot.app)}, nil
}

func (e *Ext) RemoveApps(ctx context.Context, org, agent string) error {
	// The host calls every source when deleting an agent, including orgs
	// that have never used Discord.
	st, err := e.get(org)
	if err != nil {
		return err
	}
	if len(st.Guilds) == 0 && len(st.Pending.Keys) == 0 {
		return nil
	}
	return e.RemoveApp(ctx, org, agent, "")
}

// RenameApps implements extensionapi.AppRenamer. A binding goes by its agent's
// name in the console only. The operator names the bot itself in Discord, where
// nothing here changes it, so there is no old name to report.
func (e *Ext) RenameApps(ctx context.Context, org, agent string, from []string, to string) error {
	named := func(st *state) *binding {
		if b := st.bound(agent); b != nil && slices.Contains(from, b.Name) {
			return b
		}
		return nil
	}
	st, err := e.get(org)
	if err != nil || named(&st) == nil {
		return err
	}
	var cur state
	return e.host.Update(ctx, Name, org, &cur, func() error {
		if b := named(&cur); b != nil {
			b.Name = to
		}
		return nil
	})
}

func (e *Ext) RemoveApp(ctx context.Context, org, agent, name string) error {
	return e.changeBindings(ctx, org, "", func(st *state) error {
		if name != "" {
			if b := st.bound(agent); b == nil || b.Name != name {
				return extensionapi.Errorf("not_found", "unknown Discord application")
			}
		}
		st.Bots = slices.DeleteFunc(st.Bots, func(b binding) bool { return b.Agent == agent })
		st.forgetAgent(agent)
		return nil
	})
}

// The host checks membership, browser and OAuth state. Check the current
// personal owner at both ends, including after agent deletion/recreation.
// The random link alone identifies a binding: the name before it is for the
// console's address, and a rename must not strand an approval under way.
func (e *Ext) linkable(c extensionapi.WebCaller, item string) *binding {
	st, err := e.get(c.Org)
	_, link, _ := strings.Cut(item, ".")
	if err != nil || c.UserID == "" || link == "" {
		return nil
	}
	for i := range st.Bots {
		b := &st.Bots[i]
		if b.Link != link || b.Owner != c.UserID || b.User != "" {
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

func (e *Ext) ConnectItem(_ context.Context, c extensionapi.WebCaller, item, state string) (string, error) {
	if e.linkable(c, item) == nil || state == "" {
		return "", extensionapi.Errorf("forbidden", "only the personal agent owner may link this account")
	}
	q := url.Values{"client_id": {e.app}, "response_type": {"code"}, "redirect_uri": {e.redirect()}, "scope": {"identify"}, "state": {state}}
	return "https://discord.com/oauth2/authorize?" + q.Encode(), nil
}

// ItemPage ends in a part of its own because the host appends "=OUTCOME" to it,
// and the console opens the Messaging tab only by its exact name.
func (e *Ext) ItemPage(item string) string {
	name, _, _ := strings.Cut(item, ".")
	return "hires/" + url.PathEscape(name) + "/messaging/" + Name
}

func (e *Ext) FinishItem(r *http.Request, c extensionapi.WebCaller, item, nonce, code string) string {
	b := e.linkable(c, item)
	if b == nil {
		return extensionapi.ItemForbidden
	}
	var grant struct {
		Token string `json:"access_token"`
	}
	if err := e.exchange(r.Context(), code, &grant); err != nil || grant.Token == "" {
		return extensionapi.ItemFailed
	}
	var u user
	if err := e.do(r.Context(), http.MethodGet, "/users/@me", nil, &u, "Bearer "+grant.Token); err != nil || !id(u.ID) || u.Bot || u.System {
		return extensionapi.ItemFailed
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
		return extensionapi.ItemExpired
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

// The existing console opens the extension's install URL. Keep the extra
// personal-account step on the console origin and use its item OAuth flow.
// No account information is sent to Discord until the owner clicks.
func linkPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; script-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	_, _ = w.Write([]byte(`<!doctype html><html lang="en"><meta charset="utf-8">
<title>Connect Discord</title>
<h1>Connect your personal bot</h1>
<p>Link your Discord identity, then return to Messaging to install the bot.</p>
<button>Link my Discord account</button><p role="alert"></p>
<script>
document.querySelector('button').onclick=async()=>{
 const q=new URLSearchParams(location.search);
 try {
   const res=await fetch('/api/connections/discord/items/'+encodeURIComponent(q.get('item'))+'/connect?org='+encodeURIComponent(q.get('org')), {method:'POST',headers:{'X-Context-Drop':'web'}});
   if (!res.ok) throw Error();
   location.assign((await res.json()).url);
 } catch { document.querySelector('[role=alert]').textContent='Reopen Messaging while signed in as the owner and try again.'; }
};
</script></html>`))
}
