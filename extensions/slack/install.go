package slack

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"time"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// state seals what an OAuth round trip is for ("install" a workspace, "connect" a person, or "bot"),
// the org and machine (or appID) that asked, and when the request expires, so Slack hands it back
// unchanged and unread.
func (e *Ext) state(kind, org, machine string, exp time.Time) (string, error) {
	return sdk.SealState(e.host, exp, kind, org, machine)
}

func (e *Ext) checkState(state string) (kind, org, machine string, ok bool) {
	f, ok := sdk.OpenState(e.host, state, 3)
	if !ok {
		return "", "", "", false
	}
	return f[0], f[1], f[2], true
}

// installURL is where a person approves installing the org's app into its workspace.
func (e *Ext) installURL(org, machine string) (string, *pool.Error) {
	app, err := e.appFor(org)
	if errors.Is(err, ErrNoApp) {
		return "", pool.Errorf("not_found", "%v", err)
	}
	if err != nil {
		return "", pool.Errorf("internal", "%v", err)
	}
	state, err := e.state("install", org, machine, time.Now().Add(30*time.Minute))
	if err != nil {
		return "", pool.Errorf("internal", "%v", err)
	}
	return AuthorizeURL(app.ClientID, e.redirect(), state), nil
}

func (e *Ext) handleOAuth(w http.ResponseWriter, r *http.Request) {
	if e.host.HandOff(w, r) {
		return
	}
	page := func(status int, title, body string) {
		sdk.Page(w, status, title, "<p>"+html.EscapeString(body)+"</p>")
	}
	if msg := r.URL.Query().Get("error"); msg != "" {
		page(http.StatusBadRequest, "Not connected", "Slack said: "+msg)
		return
	}
	kind, org, machine, ok := e.checkState(r.URL.Query().Get("state"))
	if !ok {
		page(http.StatusBadRequest, "Link expired", "Run the command again for a fresh link.")
		return
	}
	if kind == "connect" {
		e.finishConnect(w, r, org, machine)
		return
	}
	if kind == "bot" {
		e.finishBotInstall(w, r, org, machine) // a bot's state carries its app ID where the machine goes
		return
	}
	team, linked, err := e.installFrom(r, org, machine, r.URL.Query().Get("code"))
	if err != nil {
		page(http.StatusConflict, "Not connected", err.Error())
		return
	}
	if linked != "" {
		linked = " You (" + linked + ") are linked, so agents can reach you."
	}
	page(http.StatusOK, "Slack connected", fmt.Sprintf("Workspace %s is connected to org %s.%s Anyone in the workspace can now answer agents. You can close this tab.", team, org, linked))
}

// installFrom trades an install's code for the bot token in the workspace it was approved in, and
// connects the org to it, as by: a machine, or a person in the dashboard. Whoever approved it in Slack
// is linked too, so they can answer agents right away; it returns their name, and the workspace's.
func (e *Ext) installFrom(r *http.Request, org, by, code string) (team, linked string, err error) {
	app, err := e.appFor(org)
	if err != nil {
		return "", "", err
	}
	got, err := Exchange(r.Context(), e.API, app.ClientID, app.ClientSecret, code, e.redirect())
	if err != nil {
		return "", "", err
	}
	in := Workspace{Org: org, TeamID: got.TeamID, TeamName: got.TeamName, BotUserID: got.BotUserID, InstalledBy: by, AppID: app.ID}
	if in.SigningSealed, err = e.host.Seal(app.SigningSecret); err != nil {
		return "", "", err
	}
	if err := e.install(r.Context(), in, got.Token); err != nil {
		return "", "", err
	}
	e.host.Log().Info("slack connected", "org", org, "team", got.TeamID, "by", by)
	e.host.Connection(r, org, by, "Slack", got.TeamName, true)
	if got.InstallerID != "" {
		name := e.userName(r.Context(), Client{Token: got.Token, Base: e.API}, org, got.InstallerID)
		if err := e.addMember(Member{Org: org, UserID: got.InstallerID, Name: name, AddedBy: by}); err == nil {
			linked = name
		}
	}
	return got.TeamName, linked, nil
}

// ConnectURL implements sdk.Connecter. An owner installs the org's own app from the dashboard
// when setup made it and the workspace doesn't have it yet.
func (e *Ext) ConnectURL(org, state string) (string, bool) {
	if !e.canInstall(org) {
		return "", false
	}
	app, err := e.appFor(org)
	if err != nil {
		return "", false
	}
	return AuthorizeURL(app.ClientID, e.redirect(), state), true
}

// FinishConnect implements sdk.Connecter.
func (e *Ext) FinishConnect(r *http.Request, org, by, code string) error {
	_, _, err := e.installFrom(r, org, by, code)
	return err
}

// canInstall reports whether the org has its own app that its workspace has not installed.
func (e *Ext) canInstall(org string) bool {
	st, err := e.get(org)
	if err != nil || st.App == nil {
		return false
	}
	return len(st.Installs) == 0 || st.Installs[0].AppID != st.App.AppID
}

// Disconnect takes the org's workspace away, as `slack disconnect` does.
func (e *Ext) Disconnect(_ context.Context, org string) (bool, error) {
	_, _, err := e.workspace(org)
	if errors.Is(err, ErrNotInstalled) {
		return false, nil
	}
	return true, e.uninstall(org, false)
}

// Status is what `slack status` returns.
type Status struct {
	Configured bool `json:"configured"`
	// AppID and AppName are the org's own app (`slack setup`). InstalledAppID is the one its workspace has
	// installed; it differs from AppID until a new app is installed.
	AppID          string    `json:"app_id,omitempty"`
	AppName        string    `json:"app_name,omitempty"`
	InstalledAppID string    `json:"installed_app_id,omitempty"`
	InstalledAt    time.Time `json:"installed_at,omitzero"`
	Installed      bool      `json:"installed"`
	Team           string    `json:"team,omitempty"`
	TeamID         string    `json:"team_id,omitempty"`
	BotUserID      string    `json:"bot_user_id,omitempty"`
	Restricted     bool      `json:"restricted"`
	Mode           string    `json:"mode"`
	// Classifier says whether the server can tell questions from tasks, which auto mode needs.
	Classifier bool `json:"classifier"`
	// BotsReady says the server has the org's configuration token, so it can make agents' bots.
	BotsReady bool     `json:"bots_ready"`
	Members   []Member `json:"members"`
}

func (e *Ext) handleStatus(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	if !sdk.MachinesOnly(w, c) {
		return
	}
	out, err := e.statusFor(r.Context(), c.Org, false)
	if err != nil {
		sdk.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	sdk.WriteJSON(w, http.StatusOK, out)
}

// statusFor is how the org is connected to Slack. With fresh set, it asks Slack whether the org's app is still
// there rather than trusting the last answer.
func (e *Ext) statusFor(ctx context.Context, org string, fresh bool) (Status, error) {
	e.forgetGoneApp(ctx, org, fresh)
	st, err := e.get(org)
	if err != nil {
		return Status{}, err
	}
	out := Status{Configured: st.App != nil, BotsReady: st.BotConfig != nil, Classifier: e.Classify != nil, Members: e.members(org)}
	if st.App != nil {
		out.AppID, out.AppName = st.App.AppID, st.App.Name
	}
	if in, _, err := e.workspaceIn(st); err == nil {
		out.Installed, out.Team, out.TeamID, out.BotUserID = true, in.TeamName, in.TeamID, in.BotUserID
		out.InstalledAt, out.InstalledAppID = in.InstalledAt, in.AppID
		out.Restricted, out.Mode = in.Restricted, modeOf(in)
	} else if st.Policy != nil {
		// The app the install was of is gone; who reaches agents holds until the org installs again.
		out.Restricted, out.Mode = st.Policy.Restricted, modeOf(Workspace{Mode: st.Policy.Mode})
	}
	return out, nil
}

func modeOf(in Workspace) string {
	if in.Mode == "" {
		return ModeSend
	}
	return in.Mode
}
