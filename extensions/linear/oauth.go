package linear

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"time"

	"contextdrop.dev/context-drop/extensions/sdk"
)

func (e *Ext) redirect() string { return e.publicURL() + "/v1/linear/oauth" }

// handleOAuth finishes an install: Linear sends the admin back with a code, which becomes the app's
// token for that workspace. An install an owner started in the dashboard goes on to the dashboard,
// which finishes it there (FinishConnect).
func (e *Ext) handleOAuth(w http.ResponseWriter, r *http.Request) {
	if e.host.HandOff(w, r) {
		return
	}
	fail := func(status int, msg string) {
		sdk.Page(w, status, "Linear not connected", "<p>"+html.EscapeString(msg)+"</p>")
	}
	if !e.oauth() {
		fail(http.StatusNotImplemented, "This server has no Linear app.")
		return
	}
	if msg := r.URL.Query().Get("error"); msg != "" {
		fail(http.StatusBadRequest, "Linear said: "+msg)
		return
	}
	asked, ok := sdk.OpenState(e.host, r.URL.Query().Get("state"), 2)
	if !ok {
		fail(http.StatusBadRequest, "The link expired. Run `cdrop linear install` again.")
		return
	}
	org, machine := asked[0], asked[1]
	who, err := e.connect(r, org, machine, r.URL.Query().Get("code"))
	if errors.Is(err, sdk.ErrTaken) {
		fail(http.StatusConflict, "Linear workspace "+who.OrgName+" is already connected to another org.")
		return
	}
	if err != nil {
		fail(http.StatusBadGateway, err.Error())
		return
	}
	sdk.Page(w, http.StatusOK, "Linear connected", fmt.Sprintf("<p>Linear workspace <b>%s</b> is connected to org <b>%s</b>. Agents can comment on issues now, and replies come back to them.</p><p>You can close this tab.</p>",
		html.EscapeString(who.OrgName), html.EscapeString(org)))
}

// ConnectURL implements sdk.Connecter: with the server's Linear app, an owner approves it in
// Linear. Without one, the org connects with an API key from the CLI.
func (e *Ext) ConnectURL(_, state string) (string, bool) {
	if !e.oauth() {
		return "", false
	}
	return AuthorizeURL(e.ClientID, e.redirect(), state), true
}

// FinishConnect implements sdk.Connecter.
func (e *Ext) FinishConnect(r *http.Request, org, by, code string) error {
	if !e.oauth() {
		return errors.New("this server has no Linear app")
	}
	_, err := e.connect(r, org, by, code)
	return err
}

// connect trades an approval's code for the app's token in the workspace it was approved for, and
// connects the org to that workspace, as by: a machine, or a person in the dashboard.
func (e *Ext) connect(r *http.Request, org, by, code string) (Workspace, error) {
	ctx := r.Context()
	tok, err := Exchange(ctx, e.TokenURL, url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {e.redirect()}, "client_id": {e.ClientID}, "client_secret": {e.ClientSecret}})
	if err != nil {
		return Workspace{}, err
	}
	who, err := (Client{Auth: "Bearer " + tok.Access, URL: e.API}).Whoami(ctx)
	if err != nil {
		return Workspace{}, err
	}
	old, hadOld := e.install(org)

	in := Install{Org: org, LinearOrg: who.OrgID, Name: who.OrgName, UserID: who.UserID, UserName: who.UserName, InstalledBy: by, InstalledAt: time.Now().UTC()}
	if err := e.storeToken(&in, tok); err != nil {
		return who, err
	}
	if err := e.saveInstall(in); err != nil {
		return who, err
	}
	if hadOld {
		e.deleteWebhook(ctx, old) // an earlier API key install's webhook would deliver twice
	}
	e.host.Log().Info("linear connected", "org", org, "workspace", who.OrgID, "by", by)
	e.host.Connection(r, org, by, "Linear", who.OrgName, true)
	return who, nil
}

// Run implements sdk.Background: until ctx ends, it keeps OAuth access tokens (which last a day) fresh and
// drops routes past routeTTL.
func (e *Ext) Run(ctx context.Context) {
	ticker := time.NewTicker(cmp.Or(e.RefreshInterval, time.Hour))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := e.host.Each(Name, func(org string, raw json.RawMessage) error {
				e.maintain(ctx, org, raw)
				return nil
			})
			if err != nil {
				e.host.Log().Warn("linear background maintenance", "err", err)
			}
		}
	}
}

// maintain refreshes one org's OAuth token when it expires within RefreshWindow, and drops its old routes.
func (e *Ext) maintain(ctx context.Context, org string, raw json.RawMessage) {
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		e.host.Log().Warn("linear state unreadable", "org", org, "err", err)
		return
	}
	if e.oauth() && len(st.Installs) > 0 && st.Installs[0].RefreshSealed != "" {
		if _, err := e.refreshTokenWithin(ctx, org, cmp.Or(e.RefreshWindow, 2*time.Hour)); err != nil {
			e.host.Log().Warn("linear token refresh failed", "org", org, "err", err)
		}
	}
	old := func(r Route) bool { return time.Since(r.At) > routeTTL }
	if !slices.ContainsFunc(st.Routes, old) {
		return
	}
	err := e.update(ctx, org, func(st *state) error { st.Routes = slices.DeleteFunc(st.Routes, old); return nil })
	if err != nil {
		e.host.Log().Warn("linear routes not pruned", "org", org, "err", err)
	}
}

// ExpireTokenForTest marks an org's OAuth token as expired, so the next call refreshes it.
func (e *Ext) ExpireTokenForTest(org string) {
	_ = e.update(context.Background(), org, func(st *state) error {
		for i := range st.Installs {
			st.Installs[i].Expires = time.Now().Add(-time.Minute)
		}
		return nil
	})
}
