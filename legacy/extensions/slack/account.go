package slack

import (
	"cmp"
	"context"
	"net/http"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// A person links their Slack account from the console: they sign in with Slack, which says who they are there,
// and then open the test message the app sends them (sdk.Host.LinkAccount). From then on agents reach them on
// Slack, and what they say there is known to be theirs.

var _ sdk.ItemConnecter = (*Ext)(nil)

// accountItem is the one thing Slack connects this way: the account of whoever asks.
const accountItem = "account"

// ConnectItem implements sdk.ItemConnecter: it is where a person signs in with Slack.
func (e *Ext) ConnectItem(_ context.Context, c sdk.WebCaller, item, state string) (string, error) {
	if item != accountItem {
		return "", agentapi.Errorf("not_found", "Slack links accounts only")
	}
	if _, _, err := e.workspace(c.Org); err != nil {
		return "", agentapi.Errorf("not_found", "%v", err)
	}
	app, err := e.appFor(c.Org)
	if err != nil {
		return "", agentapi.Errorf("not_found", "%v", err)
	}
	return UserAuthorizeURL(app.ClientID, e.redirect(), state), nil
}

// FinishItem implements sdk.ItemConnecter: the account is one in the org's own workspace.
func (e *Ext) FinishItem(r *http.Request, c sdk.WebCaller, _, _, code string) (refused string) {
	failed := func(err error) string {
		e.host.Log().Warn("slack account not linked", "org", c.Org, "user", c.UserID, "err", err)
		return sdk.ItemFailed
	}
	inst, _, err := e.workspace(c.Org)
	if err != nil {
		return failed(err)
	}
	app, err := e.appFor(c.Org)
	if err != nil {
		return failed(err)
	}
	who, err := ExchangeUser(r.Context(), e.API, app.ClientID, app.ClientSecret, code, e.redirect())
	if err != nil {
		return failed(err)
	}
	if who.TeamID != inst.TeamID {
		return "workspace"
	}
	if err := e.host.LinkAccount(r, c.Org, c.UserID, "@"+who.ID, who.Name); err != nil {
		return failed(err)
	}
	return ""
}

// ItemPage implements sdk.ItemConnecter.
func (e *Ext) ItemPage(string) string { return "links/slack" }

// writer is someone who wrote on Slack: their user ID and name there, and who they are in the org, by user ID,
// once they linked their account; empty for anyone else.
type writer struct{ ID, Name, Person string }

// writer finds who a Slack user is in the org. Their name is left to look up (userName) once there is someone to
// tell it, since most of what is said in a channel is for no agent.
func (e *Ext) writer(org, user string) writer {
	return writer{ID: user, Person: e.host.LinkedPerson(org, "@"+user)}
}

// known says who wrote, for an agent. Whether the org knows them comes before the name they chose on Slack.
func (w writer) known() string {
	name := oneLineName(w.Name)
	if w.Person != "" {
		return "a person in your org, " + name
	}
	return "someone on Slack your org does not know, " + name
}

// asWriter says in ctx who wrote a Slack message and what, for what is delivered of it. It also says which message
// it is, so one message handed to several agents, or heard by several apps, is one message.
// For a hire, a DM is one conversation, and so is each thread, a message in a channel being the start of its own.
func (e *Ext) asWriter(ctx context.Context, org, app, as, agent string, w writer, team string, ev event) context.Context {
	d := sdk.MessageDetails{Team: team, App: as, Sender: w.ID, Channel: ev.Channel, ID: ev.TS, Thread: ev.ThreadTS, Reply: ev.ThreadTS != "" && ev.ThreadTS != ev.TS}
	if !d.Reply {
		d.Thread = ev.TS
	}
	route := d.Thread
	key := parentKey{Team: team, App: app, Agent: agent, Channel: ev.Channel, TS: d.Thread}
	if ev.ChannelType == "im" {
		key.Peer = w.ID
		if w.Person != "" && w.ID != "" {
			d.DirectAccount = "@" + w.ID
		}
		if !d.Reply {
			route = ""
		}
		if hireAgent(agent) {
			e.remember(org, "peer/"+team+"/"+app, ev.Channel, w.ID)
		}
	} else if channelID.MatchString(ev.Channel) && (ev.Channel[0] == 'C' || ev.Channel[0] == 'G') &&
		(ev.ChannelType == "channel" || ev.ChannelType == "group" || ev.ChannelType == "" && ev.Channel[0] == 'C') {
		// App mentions can omit channel_type. A G ID alone could also be a group DM.
		d.ChannelReplyTo = ref(ev.Channel, "")
	}
	d.ReplyTo = ref(ev.Channel, route)
	if d.Reply {
		d.Parent = e.parent(org, key)
	}
	ctx = sdk.WithMessageDetails(ctx, d)
	ctx = sdk.WithMessage(ctx, "slack:"+ev.Channel+"/"+ev.TS)
	if team = cmp.Or(ev.UserTeam, team); team != "" && w.ID != "" && ev.Channel != "" {
		ctx = sdk.WithSender(ctx, team+"/"+w.ID+"/"+ev.Channel+"/"+route)
	}
	return sdk.WithRequester(sdk.WithWords(ctx, cmp.Or(ev.Text, content(ev))), w.Person)
}
