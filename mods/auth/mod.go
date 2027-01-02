// Package auth implements sign-in and bearer credentials for one host.
package auth

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/auth/api"
	people "contextdrop.dev/context-drop/mods/people/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

type Config struct {
	GoogleBroker               bool
	Memberships                func(context.Context, string) ([]string, error)
	PublicURL                  string
	Logins                     []*Login
	OwnerEmail                 string
	AllowSignup, DirectoryOnly bool
	// OnMachineRevoke receives the full identity after commit, including on retries.
	OnMachineRevoke    func(context.Context, string) error
	OnRevoke           func(identityID string)
	OnCredentialRevoke func(identityID, credentialID string)
}

func (cfg Config) validate(context.Context) error {
	u, err := url.Parse(cfg.PublicURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme+"://"+u.Host != cfg.PublicURL ||
		!(u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())) {
		return errors.New("auth requires an HTTPS origin or HTTP loopback origin")
	}
	var google bool
	for _, l := range cfg.Logins {
		if l != nil && l.Name == "google" {
			google = true
		}
		if l != nil && l.brokered {
			if cfg.GoogleBroker || l.ClientID != cfg.PublicURL || cfg.AllowSignup || cfg.DirectoryOnly {
				return errors.New("brokered Google requires a closed tenant")
			}
			continue
		}
		if l == nil || (l.Name != "github" && l.Name != "google") || l.ClientID == "" || l.ClientSecret == "" {
			return errors.New("invalid OAuth provider")
		}
	}
	if cfg.GoogleBroker && (!google || cfg.PublicURL != brokerOrigin) {
		return errors.New("Google broker requires console origin and direct Google login")
	}
	return nil
}

func Mod(cfg Config) modkit.Definition {
	cfg.PublicURL = strings.TrimRight(cfg.PublicURL, "/")
	routes := []modkit.Route{
		{Method: "GET", Path: "/session", Handler: cfg.session},
		{Method: "POST", Path: "/logout", Handler: cfg.logout},
	}
	if !cfg.DirectoryOnly {
		routes = append(routes,
			modkit.Route{Method: "POST", Path: "/console-pins", Handler: cfg.saveConsolePins},
			modkit.Route{Method: "GET", Path: "/agents-layout", Handler: cfg.agentsLayout},
			modkit.Route{Method: "POST", Path: "/agents-layout", Handler: cfg.agentsLayout},
			modkit.Route{Method: "GET", Path: "/device", Handler: cfg.devicePage},
			modkit.Route{Method: "POST", Path: "/device/start", Handler: cfg.deviceStart},
			modkit.Route{Method: "POST", Path: "/device/approve", Handler: cfg.deviceApprove},
			modkit.Route{Method: "POST", Path: "/device/poll", Handler: devicePoll})
	}
	for _, l := range cfg.Logins {
		if l == nil {
			continue
		}
		if cfg.GoogleBroker && l.Name == "google" {
			routes = append(routes, modkit.Route{Method: "GET", Path: "/broker/start", Handler: cfg.brokerStart(l)}, modkit.Route{Method: "POST", Path: "/broker/redeem", Handler: l.redeem})
		}
		routes = append(routes,
			modkit.Route{Method: "GET", Path: "/" + l.Name + "/start", Handler: cfg.start(l)},
			modkit.Route{Method: "GET", Path: "/" + l.Name + "/callback", Handler: cfg.callback(l)})
	}
	return modkit.Definition{
		Name: api.Name, Version: "1.0.0", Description: "Organization sign-in and credentials",
		Requires:    map[string]string{storage.Name: "1.1.0", people.Name: "1.0.0"},
		Permissions: []string{storage.QueryMethod, storage.TransactionMethod, people.CreateMethod, people.UpdateMethod, people.GetMethod, api.RevokeMethod},
		Start:       cfg.validate, Routes: routes,
		Methods: map[string]modkit.Method{
			"invite":          modkit.Handle("Invite or renew a verified email for seven days; share the sign-in URL manually", cfg.invite),
			"invitations":     modkit.Handle("List active invitations as the organization owner", cfg.invitations),
			"cancelInvite":    modkit.Handle("Cancel a pending invitation by email", cancelInvite),
			"createKey":       modkit.Handle("Create a personal API key and return its bearer once", createKey),
			"listCredentials": modkit.Handle("List up to 100 active personal credentials after an optional ID", list),
			"revoke":          modkit.Handle("Revoke a personal credential by ID", cfg.revoke),
		},
	}
}

func (cfg Config) cookie(name, value string, age int) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, MaxAge: age, Path: "/", HttpOnly: true, Secure: strings.HasPrefix(cfg.PublicURL, "https://"), SameSite: http.SameSiteLaxMode}
}

const SessionCookie = "cd_session"

func current(ctx modkit.Context, r *http.Request) (Credential, error) {
	cookie, err := r.Cookie(SessionCookie)
	if err != nil {
		return Credential{}, denied
	}
	c, err := inspect(ctx, cookie.Value)
	if err != nil || c.Kind != "session" {
		return Credential{}, denied
	}
	return c, nil
}

func (cfg Config) session(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	c, err := current(ctx, r)
	if err != nil {
		w.WriteHeader(401)
		return
	}
	p, err := people.Get(ctx, c.PersonID)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	result := args{"credential": c, "person": p, "directory_only": cfg.DirectoryOnly}
	if !cfg.DirectoryOnly {
		// Don't block sign-in or offer to overwrite an unreadable preference.
		if pins, err := one[[]string](ctx, "consolePins", args{"person": c.PersonID}); err == nil {
			result["console_pins"] = pins
		}
	}
	if cfg.Memberships != nil {
		statement := "visit"
		if cfg.DirectoryOnly {
			statement = "subject"
		}
		subjects, err := storage.Query[string](ctx, statement, args{"person": c.PersonID})
		if err != nil {
			w.WriteHeader(503)
			return
		}
		if len(subjects) == 1 {
			orgs, err := cfg.Memberships(ctx, subjects[0])
			if err != nil {
				w.WriteHeader(503)
				return
			}
			result["memberships"] = orgs
		}
	}
	respond(w, result)
}

func (cfg Config) logout(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != cfg.PublicURL {
		w.WriteHeader(403)
		return
	}
	c, err := current(ctx, r)
	if err != nil {
		w.WriteHeader(401)
		return
	}
	if _, err := cfg.revoke(ctx, api.RevokeInput{ID: c.ID}); err != nil {
		w.WriteHeader(503)
		return
	}
	http.SetCookie(w, cfg.cookie(SessionCookie, "", -1))
	w.WriteHeader(204)
}
