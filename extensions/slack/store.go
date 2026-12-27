package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

// Workspace is an org's connection to one Slack workspace. The bot token is stored sealed.
type Workspace struct {
	Org         string    `json:"org"`
	TeamID      string    `json:"team_id"`
	TeamName    string    `json:"team_name"`
	BotUserID   string    `json:"bot_user_id"`
	TokenSealed string    `json:"token_sealed"`
	InstalledBy string    `json:"installed_by"`
	InstalledAt time.Time `json:"installed_at"`
	// AppID is the org's own app this install is of, and SigningSealed that app's signing secret, so
	// its events still check out while a newer app waits to be installed. Both are empty for the
	// server's shared app.
	AppID         string `json:"app_id,omitempty"`
	SigningSealed string `json:"signing_secret_sealed,omitempty"`
	// Restricted limits agents to linked members. Off by default: anyone in the workspace can reach agents.
	Restricted bool `json:"restricted,omitempty"`
	// Mode says what a person's message to an agent becomes: ModeSend (empty) or ModeAuto.
	Mode string `json:"mode,omitempty"`
}

// Member is a Slack user linked to an org. Only members' DMs and thread replies reach agents.
type Member struct {
	Org     string    `json:"org"`
	UserID  string    `json:"user_id"`
	Name    string    `json:"name"`
	AddedBy string    `json:"added_by"`
	AddedAt time.Time `json:"added_at"`
}

// Route sends a Slack conversation's replies to agents: a thread (Channel, TS) to every agent that
// posted in it, and a DM (Channel, TS "") to the agent that last opened it.
type Route struct {
	Org     string    `json:"org"`
	Channel string    `json:"channel"`
	TS      string    `json:"ts,omitempty"`
	Agents  []string  `json:"agents"`
	At      time.Time `json:"at"`
	// App is set for a thread a bot is in: replies there reach the bot's agent through the bot.
	App string `json:"app,omitempty"`
	// Overheard is set for a thread a bot is in because its agent overheard the message at its top: the agent
	// may answer there, and replies there reach it, but they do not give it the channel as a message said to
	// it does.
	Overheard bool `json:"overheard,omitempty"`
}

// OrgApp is a Slack app an org made for itself with `slack setup`, so it has its own name and picture.
// Its secrets are stored sealed.
type OrgApp struct {
	AppID               string    `json:"app_id"`
	Name                string    `json:"name"`
	ClientID            string    `json:"client_id"`
	ClientSecretSealed  string    `json:"client_secret_sealed"`
	SigningSecretSealed string    `json:"signing_secret_sealed"`
	CreatedBy           string    `json:"created_by"`
	CreatedAt           time.Time `json:"created_at"`
}

// state is what the extension saves, under the keys app, installs, members, and routes.
type state struct {
	App      *OrgApp     `json:"app,omitempty"`
	Installs []Workspace `json:"installs,omitempty"`
	Members  []Member    `json:"members,omitempty"`
	Routes   []Route     `json:"routes,omitempty"`
	// Relays count agents' messages in a row in a thread, since a person last spoke there (see hear.go).
	Relays []Relay `json:"relays,omitempty"`
	// BotConfig and Bots are agents' own Slack apps (see bots.go).
	BotConfig *BotConfig `json:"bot_config,omitempty"`
	Bots      []Bot      `json:"bots,omitempty"`
	// Policy is who reaches agents and how, kept from an install whose app Slack deleted, until the org
	// installs again: bots still deliver, and the policy must hold meanwhile.
	Policy *Policy `json:"policy,omitempty"`
}

// Policy is the part of an install that says who may reach agents, and what their messages become.
type Policy struct {
	Restricted bool   `json:"restricted,omitempty"`
	Mode       string `json:"mode,omitempty"`
}

// routeTTL is how long a route lives after its last use.
const routeTTL = 30 * 24 * time.Hour

// ErrNotInstalled means the org has not connected a Slack workspace.
var ErrNotInstalled = errors.New("this org has not connected Slack; run `cdrop slack setup`")

// ErrNoApp means the org has no Slack app of its own and the server offers none to share.
var ErrNoApp = errors.New("this org has no Slack app yet; run `cdrop slack setup`")

// creds are what the server needs to install a Slack app and check its requests.
type creds struct {
	AppID, ClientID, ClientSecret, SigningSecret string
	// Own is set for the org's own app, rather than the server's shared one.
	Own bool
}

// appFor returns the app an org uses: its own, or else the server's shared app.
func (e *Ext) appFor(org string) (creds, error) {
	st, err := e.get(org)
	if err != nil {
		return creds{}, err
	}
	if a := st.App; a != nil {
		secret, err := e.unseal(a.ClientSecretSealed)
		if err != nil {
			return creds{}, err
		}
		signing, err := e.unseal(a.SigningSecretSealed)
		if err != nil {
			return creds{}, err
		}
		return creds{AppID: a.AppID, ClientID: a.ClientID, ClientSecret: secret, SigningSecret: signing, Own: true}, nil
	}
	if e.ClientID != "" {
		return creds{ClientID: e.ClientID, ClientSecret: e.ClientSecret, SigningSecret: e.SigningSecret}, nil
	}
	return creds{}, ErrNoApp
}

// saveApp makes a newly created app the org's own, replacing any earlier one, which it returns.
func (e *Ext) saveApp(org, machine, name string, app App) (*OrgApp, error) {
	secret, err := e.seal(app.ClientSecret)
	if err != nil {
		return nil, err
	}
	signing, err := e.seal(app.SigningSecret)
	if err != nil {
		return nil, err
	}
	var prev *OrgApp
	err = e.update(org, func(st *state) error {
		prev = st.App
		st.App = &OrgApp{AppID: app.ID, Name: name, ClientID: app.ClientID, ClientSecretSealed: secret, SigningSecretSealed: signing,
			CreatedBy: machine, CreatedAt: time.Now().UTC()}
		return nil
	})
	return prev, err
}

// restoreApp puts back the org's earlier app in place of appID, when appID could not be finished.
func (e *Ext) restoreApp(org, appID string, prev *OrgApp) error {
	return e.update(org, func(st *state) error {
		if st.App == nil || st.App.AppID != appID {
			return errNoChange
		}
		st.App = prev
		return nil
	})
}

// get reads an org's state.
func (e *Ext) get(org string) (state, error) {
	var st state
	_, err := e.host.Get(Name, org, &st)
	return st, err
}

// update changes an org's state, with no other server changing it in between.
func (e *Ext) update(org string, fn func(*state) error) error {
	var st state
	return e.host.Update(context.Background(), Name, org, &st, func() error { return fn(&st) })
}

// index makes sure every installed workspace is claimed by its org, for state saved before workspaces
// were claimed.
func (e *Ext) index() error {
	return e.host.Each(Name, func(org string, data json.RawMessage) error {
		var st state
		if err := json.Unmarshal(data, &st); err != nil {
			return err
		}
		for _, i := range st.Installs {
			if err := e.host.Claim(Name, i.TeamID, org); err != nil {
				e.log().Warn("slack workspace held by two orgs", "team", i.TeamID, "org", org, "err", err)
			}
		}
		for _, b := range st.Bots {
			if b.AppID != "" {
				if err := e.host.Claim(appKey, b.AppID, org); err != nil {
					e.log().Warn("slack bot app held by two orgs", "app", b.AppID, "org", org, "err", err)
				}
			}
		}
		return nil
	})
}

// taken is a workspace another org has connected.
type taken struct{ team string }

func (t taken) Error() string {
	return "Slack workspace " + t.team + " is already connected to another org"
}
func (taken) Unwrap() error { return extensionapi.ErrTaken }

// install connects an org to a workspace, replacing any earlier connection. A workspace belongs to
// one org at a time, since its events must reach exactly one org.
func (e *Ext) install(ctx context.Context, in Workspace, token string) error {
	if !e.shost.HasOrg(ctx, in.Org) {
		return fmt.Errorf("org %s not found", in.Org)
	}
	sealed, err := e.seal(token)
	if err != nil {
		return err
	}
	if err := e.host.Claim(Name, in.TeamID, in.Org); errors.Is(err, extensionapi.ErrTaken) {
		return taken{in.TeamName}
	} else if err != nil {
		return err
	}
	var old string
	err = e.update(in.Org, func(st *state) error {
		if len(st.Installs) > 0 {
			old = st.Installs[0].TeamID
			in.Restricted = st.Installs[0].Restricted
			in.Mode = st.Installs[0].Mode
		} else if st.Policy != nil {
			in.Restricted, in.Mode = st.Policy.Restricted, st.Policy.Mode
		}
		st.Policy = nil
		in.TokenSealed = sealed
		in.InstalledAt = time.Now().UTC()
		st.Installs = []Workspace{in}
		return nil
	})
	if err != nil {
		// Free the workspace unless the org's saved install uses it (another install may have won).
		if cur, _, werr := e.workspace(in.Org); errors.Is(werr, ErrNotInstalled) || (werr == nil && cur.TeamID != in.TeamID) {
			_ = e.host.Release(Name, in.TeamID, in.Org)
		}
		return err
	}
	if old != "" && old != in.TeamID {
		_ = e.host.Release(Name, old, in.Org)
	}
	return nil
}

// uninstall forgets an org's workspace, its members, and its routes. It keeps the org's own app, so
// `slack install` can put it back, unless dropApp is set: then the org goes back to the server's shared app.
func (e *Ext) uninstall(org string, dropApp bool) error {
	var teams []string
	err := e.update(org, func(st *state) error {
		for _, i := range st.Installs {
			teams = append(teams, i.TeamID)
		}
		*st = state{App: st.App, BotConfig: st.BotConfig, Bots: st.Bots}
		if dropApp {
			st.App = nil
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, t := range teams {
		_ = e.host.Release(Name, t, org)
	}
	return nil
}

// restricted says only linked people may reach the org's agents: by its install, or by the policy kept from
// one whose app was deleted.
func (e *Ext) restricted(org string) bool {
	st, err := e.get(org)
	if err != nil {
		return false
	}
	if len(st.Installs) > 0 {
		return st.Installs[0].Restricted
	}
	return st.Policy != nil && st.Policy.Restricted
}

// workspace returns an org's install and its unsealed bot token.
func (e *Ext) workspace(org string) (Workspace, string, error) {
	st, err := e.get(org)
	if err != nil {
		return Workspace{}, "", err
	}
	return e.workspaceIn(st)
}

func (e *Ext) workspaceIn(st state) (Workspace, string, error) {
	if len(st.Installs) == 0 {
		return Workspace{}, "", ErrNotInstalled
	}
	w := st.Installs[0]
	tok, err := e.unseal(w.TokenSealed)
	return w, tok, err
}

// byTeam returns the install for a workspace, for routing its events.
func (e *Ext) byTeam(team string) (Workspace, string, error) {
	org, ok, err := e.host.Owner(Name, team)
	if err != nil {
		return Workspace{}, "", err
	}
	if !ok {
		return Workspace{}, "", ErrNotInstalled
	}
	w, tok, err := e.workspace(org)
	if err == nil && w.TeamID != team {
		return Workspace{}, "", ErrNotInstalled
	}
	return w, tok, err
}

// addMember links a Slack user to an org.
func (e *Ext) addMember(m Member) error {
	m.AddedAt = time.Now().UTC()
	return e.update(m.Org, func(st *state) error {
		st.Members = append(slices.DeleteFunc(st.Members, func(x Member) bool { return x.UserID == m.UserID }), m)
		return nil
	})
}

// errNoChange makes update write nothing.
var errNoChange = errors.New("no change")

// removeMember unlinks a Slack user; it reports whether one was linked.
func (e *Ext) removeMember(org, user string) (bool, error) {
	err := e.update(org, func(st *state) error {
		n := len(st.Members)
		st.Members = slices.DeleteFunc(st.Members, func(x Member) bool { return x.UserID == user })
		if len(st.Members) == n {
			return errNoChange
		}
		return nil
	})
	if errors.Is(err, errNoChange) {
		return false, nil
	}
	return err == nil, err
}

// members lists an org's linked Slack users.
func (e *Ext) members(org string) []Member {
	st, _ := e.get(org)
	if st.Members == nil {
		return []Member{}
	}
	return st.Members
}

// asPerson says in ctx who sent a Slack message, for what is delivered for them: the person who owns the
// machine their Slack account was linked from. Someone nobody linked is nobody the org knows. It also says
// which message it is, so one message handed to several agents, or heard by several apps, is one message.
func (e *Ext) asPerson(ctx context.Context, org, team string, ev event) context.Context {
	ctx = extensionapi.WithMessage(ctx, "slack:"+ev.Channel+"/"+ev.TS)
	if workspace, user := firstNonEmpty(ev.UserTeam, team), ev.User; workspace != "" && user != "" && ev.Channel != "" {
		// A DM's top-level messages share one context. A thread has its
		// own context, and public/channel replies use the root timestamp.
		root := ev.ThreadTS
		if root == "" && ev.ChannelType != "im" {
			root = ev.TS
		}
		ctx = extensionapi.WithSender(ctx, workspace+"/"+user+"/"+ev.Channel+"/"+root)
	}
	m, ok := e.Member(org, ev.User)
	if !ok || m.AddedBy == "" {
		return ctx
	}
	id, _ := e.host.Person(org, m.AddedBy)
	return extensionapi.WithRequester(ctx, id)
}

// Member returns the linked member with this Slack user ID.
func (e *Ext) Member(org, user string) (Member, bool) {
	for _, m := range e.members(org) {
		if m.UserID == user {
			return m, true
		}
	}
	return Member{}, false
}

// route sends replies in a conversation to an agent. For a thread (ts set), the agent joins everyone
// already in it; for a DM (ts empty), it replaces the agent that opened the DM before.
func (e *Ext) route(org, channel, ts, agent string) error {
	return e.update(org, func(st *state) error {
		now := time.Now().UTC()
		st.Routes = slices.DeleteFunc(st.Routes, func(r Route) bool { return now.Sub(r.At) > routeTTL })
		for i := range st.Routes {
			r := &st.Routes[i]
			if r.App != "" || r.Channel != channel || r.TS != ts {
				continue
			}
			r.At = now
			if ts == "" {
				r.Agents = []string{agent}
			} else if !slices.Contains(r.Agents, agent) {
				r.Agents = append(r.Agents, agent)
			}
			return nil
		}
		st.Routes = append(st.Routes, Route{Org: org, Channel: channel, TS: ts, Agents: []string{agent}, At: now})
		return nil
	})
}

// unroute stops replies going to agents that have ended, and forgets a conversation once none are
// left. In a channel that is one thread; a DM is one conversation, so it is the DM and every thread
// in it. An agent that posts there again joins it again. It reports whether any were routed there.
func (e *Ext) unroute(org, channel, ts string, dm bool, gone []string) (bool, error) {
	err := e.update(org, func(st *state) error {
		changed := false
		for i := range st.Routes {
			r := &st.Routes[i]
			if r.App != "" || r.Channel != channel || (!dm && r.TS != ts) {
				continue
			}
			n := len(r.Agents)
			r.Agents = slices.DeleteFunc(r.Agents, func(a string) bool { return slices.Contains(gone, a) })
			changed = changed || len(r.Agents) != n
		}
		st.Routes = slices.DeleteFunc(st.Routes, func(r Route) bool { return r.Channel == channel && len(r.Agents) == 0 })
		if !changed {
			return errNoChange
		}
		return nil
	})
	if errors.Is(err, errNoChange) {
		return false, nil
	}
	return err == nil, err
}

// routed returns the agents a conversation's replies go to.
func (e *Ext) routed(org, channel, ts string) []string {
	st, _ := e.get(org)
	for _, r := range st.Routes {
		if r.App == "" && r.Channel == channel && r.TS == ts && time.Since(r.At) <= routeTTL {
			return r.Agents
		}
	}
	return nil
}

// Connect installs a workspace for an org without the OAuth round trip, for tests and tools.
func (e *Ext) Connect(w Workspace, token string) error {
	return e.install(context.Background(), w, token)
}

// setRestricted turns the linked-members-only rule on or off for an org's workspace.
func (e *Ext) setRestricted(org string, on bool) error {
	return e.update(org, func(st *state) error {
		if len(st.Installs) == 0 {
			if st.Policy == nil {
				return ErrNotInstalled
			}
			st.Policy.Restricted = on
			return nil
		}
		st.Installs[0].Restricted = on
		return nil
	})
}

// setMode sets what people's Slack messages to agents become: queued prompts, asks, or either.
func (e *Ext) setMode(org, mode string) error {
	return e.update(org, func(st *state) error {
		if mode == ModeSend {
			mode = ""
		}
		if len(st.Installs) == 0 {
			if st.Policy == nil {
				return ErrNotInstalled
			}
			st.Policy.Mode = mode
			return nil
		}
		st.Installs[0].Mode = mode
		return nil
	})
}
