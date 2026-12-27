package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// ── install ─────────────────────────────────────────────────────────────────

// state seals what an OAuth round trip is for ("install" a workspace, "connect" a person, or "bot"),
// the org and machine (or appID) that asked, and when the request expires, so Slack hands it back
// unchanged and unread.
func (e *Ext) state(kind, org, machine string, exp time.Time) (string, error) {
	return extensionapi.SealState(e.host, exp, kind, org, machine)
}

func (e *Ext) checkState(state string) (kind, org, machine string, ok bool) {
	f, ok := extensionapi.OpenState(e.host, state, 3)
	if !ok {
		return "", "", "", false
	}
	return f[0], f[1], f[2], true
}

// installURL is where a person approves installing the org's app into its workspace.
func (e *Ext) installURL(org, machine string) (string, *pool.Error) {
	app, err := e.appFor(org)
	if err == nil && !app.Own && !e.onShared(org) {
		err = ErrNoApp
	}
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

func (e *Ext) handleInstall(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	link, perr := e.installURL(c.Org, c.Machine)
	if perr != nil {
		extensionapi.Fail(w, perr)
		return
	}
	// The link is what connects a workspace, so an owner approves before the machine gets it.
	if !e.shost.Approved(w, r, c, Name+".connect", "install") {
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, map[string]string{"url": link})
}

func (e *Ext) handleOAuth(w http.ResponseWriter, r *http.Request) {
	if e.shost.HandOff(w, r) {
		return
	}
	page := func(status int, title, body string) {
		extensionapi.Page(w, status, title, "<p>"+html.EscapeString(body)+"</p>")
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
	in := Workspace{Org: org, TeamID: got.TeamID, TeamName: got.TeamName, BotUserID: got.BotUserID, InstalledBy: by}
	if app.Own {
		in.AppID = app.AppID
		if in.SigningSealed, err = e.seal(app.SigningSecret); err != nil {
			return "", "", err
		}
	}
	if err := e.install(r.Context(), in, got.Token); err != nil {
		return "", "", err
	}
	e.log().Info("slack connected", "org", org, "team", got.TeamID, "by", by)
	e.shost.Connection(r.Context(), r, org, by, "Slack", got.TeamName, true)
	if got.InstallerID != "" {
		name := e.userName(r.Context(), Client{Token: got.Token, Base: e.API}, org, got.InstallerID)
		if err := e.addMember(Member{Org: org, UserID: got.InstallerID, Name: name, AddedBy: by}); err == nil {
			linked = name
		}
	}
	return got.TeamName, linked, nil
}

// ConnectURL implements extensionapi.Connecter. An owner installs the org's own app from the dashboard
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

// FinishConnect implements extensionapi.Connecter.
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

// onShared reports whether the org's workspace has the server's shared app, from before every org had its
// own: it may install that again, until it runs `slack setup`.
func (e *Ext) onShared(org string) bool {
	st, err := e.get(org)
	return err == nil && e.ClientID != "" && st.App == nil && len(st.Installs) > 0 && st.Installs[0].AppID == ""
}

func (e *Ext) handleUninstall(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		App bool `json:"app"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	// Forgetting the org's own app is a different change from disconnecting: an approval for one is not
	// one for the other.
	binding := ""
	if in.App {
		binding = "app"
	}
	if !e.shost.Approved(w, r, c, Name+".disconnect", binding) {
		return
	}
	if err := e.uninstall(c.Org, in.App); err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.shost.Connection(r.Context(), r, c.Org, c.Machine, "Slack", "", false)
	extensionapi.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Disconnect takes the org's workspace away, as `slack uninstall` does.
func (e *Ext) Disconnect(_ context.Context, org string) (bool, error) {
	_, _, err := e.workspace(org)
	if errors.Is(err, ErrNotInstalled) {
		return false, nil
	}
	return true, e.uninstall(org, false)
}
