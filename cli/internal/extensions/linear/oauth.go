package linear

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
)

const (
	defaultRefreshInterval = time.Hour
	defaultRefreshWindow   = 2 * time.Hour
	connectStatePrefix     = "cdc_"
)

func (e *Ext) redirect(ctx context.Context) string {
	return e.publicURL(ctx) + "/v1/linear/oauth"
}

// state signs which org and machine started an install, and when the request expires.
func (e *Ext) state(org, machine string, exp time.Time) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(org + "\n" + machine + "\n" + strconv.FormatInt(exp.Unix(), 10)))
	mac := hmac.New(sha256.New, []byte(e.ClientSecret))
	mac.Write([]byte(payload))
	return payload + "." + hex.EncodeToString(mac.Sum(nil))
}

func (e *Ext) checkState(state string) (org, machine string, ok bool) {
	payload, sig, found := strings.Cut(state, ".")
	if !found {
		return "", "", false
	}
	mac := hmac.New(sha256.New, []byte(e.ClientSecret))
	mac.Write([]byte(payload))
	if !hmac.Equal([]byte(sig), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		return "", "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return "", "", false
	}
	parts := strings.Split(string(raw), "\n")
	if len(parts) != 3 {
		return "", "", false
	}
	exp, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || time.Now().After(time.Unix(exp, 0)) {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// handleOAuth finishes an install: Linear sends the admin back with a code, which becomes the app's
// token for that workspace. An install an owner started in the dashboard goes on to the dashboard,
// which finishes it there (FinishConnect).
func (e *Ext) handleOAuth(w http.ResponseWriter, r *http.Request) {
	if e.host != nil {
		if e.host.HandOff(w, r) {
			return
		}
	} else if strings.HasPrefix(r.URL.Query().Get("state"), connectStatePrefix) {
		origin := strings.TrimRight(strings.TrimSpace(e.ConsoleURL), "/")
		if origin == "" {
			origin = e.publicURL(r.Context())
		}
		if origin != "" {
			target := origin + "/connect/done"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
	}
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
	org, machine, ok := e.checkState(r.URL.Query().Get("state"))
	if !ok {
		fail(http.StatusBadRequest, "The link expired. Run `cdrop linear install` again.")
		return
	}
	who, err := e.connect(r, org, machine, r.URL.Query().Get("code"))
	if isTakenError(err) {
		fail(http.StatusConflict, "Linear workspace "+who.OrgName+" is already connected to another org.")
		return
	}
	if err != nil {
		fail(http.StatusBadGateway, err.Error())
		return
	}
	extensions.Page(w, http.StatusOK, "Linear connected", fmt.Sprintf("<p>Linear workspace <b>%s</b> is connected to org <b>%s</b>. Agents can comment on issues now, and replies come back to them.</p><p>You can close this tab.</p>",
		html.EscapeString(who.OrgName), html.EscapeString(org)))
}

// ConnectURL implements extensions.Connecter: with the server's Linear app, an owner approves it in
// Linear. Without one, the org connects with an API key from the CLI.
func (e *Ext) ConnectURL(_, state string) (string, bool) {
	return e.connectURL(context.Background(), state)
}

func (e *Ext) connectURL(ctx context.Context, state string) (string, bool) {
	if !e.oauth() {
		return "", false
	}
	return AuthorizeURL(e.ClientID, e.redirect(ctx), state), true
}

// FinishConnect implements extensions.Connecter.
func (e *Ext) FinishConnect(r *http.Request, org, by, code string) error {
	if !e.oauth() {
		return errors.New("this server has no Linear app")
	}
	_, err := e.connect(r, org, by, code)
	if isTakenError(err) {
		return fmt.Errorf("%w: %w", extensions.ErrTaken, err)
	}
	return err
}

// connect trades an approval's code for the app's token in the workspace it was approved for, and
// connects the org to that workspace, as by: a machine, or a person in the dashboard.
func (e *Ext) connect(r *http.Request, org, by, code string) (Workspace, error) {
	ctx := context.Background()
	if r != nil {
		ctx = r.Context()
	}
	tok, err := Exchange(ctx, e.TokenURL, url.Values{"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {e.redirect(ctx)}, "client_id": {e.ClientID}, "client_secret": {e.ClientSecret}})
	if err != nil {
		return Workspace{}, err
	}
	who, err := (Client{Auth: "Bearer " + tok.Access, URL: e.API}).Whoami(ctx)
	if err != nil {
		return Workspace{}, err
	}
	old, hadOld := e.install(org)
	oldOwnStore := e.useOwnStore(org)
	ownStore := e.useOwnStoreForNewInstall(org)

	in := Install{Org: org, LinearOrg: who.OrgID, Name: who.OrgName, UserID: who.UserID, UserName: who.UserName, InstalledBy: by, InstalledAt: time.Now().UTC()}
	if err := e.storeTokenFor(org, &in, tok, ownStore); err != nil {
		return who, err
	}
	if err := e.saveInstall(in, ownStore); err != nil {
		return who, err
	}
	if hadOld {
		e.deleteWebhook(ctx, old, oldOwnStore) // an earlier API key install's webhook would deliver twice
	}
	e.log().Info("linear connected", "org", org, "workspace", who.OrgID, "by", by)
	e.recordConnection(ctx, r, org, by, "Linear", who.OrgName, true)
	return who, nil
}

// Run implements extensions.Background: proactively refreshes expiring OAuth access tokens (which
// last a day) and prunes expired 30-day routes and webhook dedupe entries until ctx ends.
func (e *Ext) Run(ctx context.Context) {
	interval := e.RefreshInterval
	if interval <= 0 {
		interval = defaultRefreshInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := e.Maintenance(ctx); err != nil {
				e.log().Warn("linear background maintenance", "err", err)
			}
		}
	}
}

// Maintenance performs one pass of proactive OAuth token refresh and expired-route / dedupe cleanup.
func (e *Ext) Maintenance(ctx context.Context) error {
	window := e.RefreshWindow
	if window <= 0 {
		window = defaultRefreshWindow
	}
	seen := map[string]bool{}
	var errs []error

	handleOrg := func(org string, st state) {
		if seen[org] {
			return
		}
		seen[org] = true
		if e.oauth() && len(st.Installs) > 0 {
			in := st.Installs[0]
			if in.TokenSealed != "" && in.RefreshSealed != "" && time.Until(in.Expires) <= window {
				if _, err := e.refreshTokenWithin(ctx, org, window); err != nil {
					e.log().Warn("linear token refresh failed", "org", org, "err", err)
					errs = append(errs, fmt.Errorf("refresh %s: %w", org, err))
				}
			}
		}
		now := time.Now().UTC()
		hasExpired := false
		for _, r := range st.Routes {
			if now.Sub(r.At) > routeTTL {
				hasExpired = true
				break
			}
		}
		if hasExpired {
			if err := e.update(ctx, org, func(cur *state) error {
				cur.Routes = slices.DeleteFunc(cur.Routes, func(r Route) bool { return now.Sub(r.At) > routeTTL })
				return nil
			}); err != nil {
				errs = append(errs, fmt.Errorf("prune routes %s: %w", org, err))
			}
		}
	}

	if e.Store != nil {
		if err := e.Store.Each(func(org string, st state) error {
			handleOrg(org, st)
			return nil
		}); err != nil {
			errs = append(errs, err)
		}
		if err := e.Store.PruneOnce(ctx, time.Hour); err != nil {
			errs = append(errs, err)
		}
	}
	if e.host != nil {
		if err := e.host.Each(Name, func(org string, raw json.RawMessage) error {
			if seen[org] {
				return nil
			}
			var st state
			if err := json.Unmarshal(raw, &st); err != nil {
				return err
			}
			handleOrg(org, st)
			return nil
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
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
