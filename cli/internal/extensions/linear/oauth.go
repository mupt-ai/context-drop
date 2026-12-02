package linear

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
)

func (e *Ext) redirect() string {
	return strings.TrimRight(e.host.PublicURL(), "/") + "/v1/linear/oauth"
}

// handleOAuth finishes an install: Linear sends the admin back with a code, which becomes the app's
// token for that workspace.
func (e *Ext) handleOAuth(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, msg string) {
		extensions.Page(w, status, "Linear not connected", "<p>"+html.EscapeString(msg)+"</p>")
	}
	if !e.oauth() {
		fail(http.StatusNotImplemented, "This server has no Linear app.")
		return
	}
	if msg := r.URL.Query().Get("error"); msg != "" {
		fail(http.StatusBadRequest, "Linear said: "+msg)
		return
	}
	f, ok := extensions.OpenState(e.host, r.URL.Query().Get("state"), 2)
	if !ok {
		fail(http.StatusBadRequest, "The link expired. Run `context-drop linear install` again.")
		return
	}
	org, machine := f[0], f[1]
	tok, err := Exchange(r.Context(), e.TokenURL, url.Values{"grant_type": {"authorization_code"}, "code": {r.URL.Query().Get("code")},
		"redirect_uri": {e.redirect()}, "client_id": {e.ClientID}, "client_secret": {e.ClientSecret}})
	if err != nil {
		fail(http.StatusBadGateway, err.Error())
		return
	}
	who, err := (Client{Auth: "Bearer " + tok.Access, URL: e.API}).Whoami(r.Context())
	if err != nil {
		fail(http.StatusBadGateway, err.Error())
		return
	}
	in := Install{Org: org, LinearOrg: who.OrgID, Name: who.OrgName, UserID: who.UserID, UserName: who.UserName, InstalledBy: machine, InstalledAt: time.Now().UTC()}
	if err := e.storeToken(&in, tok); err != nil {
		fail(http.StatusInternalServerError, err.Error())
		return
	}
	old, _ := e.install(org)
	if err := e.saveInstall(in); err != nil {
		if errors.Is(err, errTaken) {
			fail(http.StatusConflict, "Linear workspace "+who.OrgName+" is already connected to another org.")
			return
		}
		fail(http.StatusInternalServerError, err.Error())
		return
	}
	e.deleteWebhook(r.Context(), old) // an earlier API key install's webhook would deliver twice
	e.host.Log().Info("linear connected", "org", org, "workspace", who.OrgID, "by", machine)
	e.host.Connection(r, org, machine, "Linear", who.OrgName, true)
	extensions.Page(w, http.StatusOK, "Linear connected", fmt.Sprintf("<p>Linear workspace <b>%s</b> is connected to org <b>%s</b>. Agents can comment on issues now, and replies come back to them.</p><p>You can close this tab.</p>",
		html.EscapeString(who.OrgName), html.EscapeString(org)))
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
