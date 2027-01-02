package auth

import (
	"net/http"
	"net/url"
	"strings"

	"contextdrop.dev/context-drop/modkit"
	people "contextdrop.dev/context-drop/mods/people/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func localPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.IsAbs() || u.Host != "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(u.Path, "//") || strings.Contains(u.Path, "\\") {
		return "/"
	}
	return u.RequestURI()
}

type handler = func(modkit.Context, http.ResponseWriter, *http.Request)

func (cfg Config) redirect(l *Login) string { return cfg.PublicURL + "/auth/" + l.Name + "/callback" }

func (cfg Config) authorize(w http.ResponseWriter, r *http.Request, l *Login, state, verifier string) {
	q := url.Values{"response_type": {"code"}, "client_id": {l.ClientID}, "scope": {l.Scope}, "state": {state},
		"redirect_uri": {cfg.redirect(l)}, "code_challenge": {hash(verifier)}, "code_challenge_method": {"S256"}}
	http.Redirect(w, r, l.AuthURL+"?"+q.Encode(), 302)
}

func (l *Login) verifierCookie() string {
	if l.brokered {
		return "__Host-cdrop-oauth"
	}
	return "cd_oauth"
}

func (cfg Config) start(l *Login) handler {
	return func(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
		state, verifier := secret(), secret()
		_, err := storage.Query[string](ctx, "begin", args{"proof": hash(l.Name + "." + state + "." + verifier), "next": localPath(r.URL.Query().Get("next"))})
		if err != nil {
			w.WriteHeader(503)
			return
		}
		privateResponse(w)
		http.SetCookie(w, cfg.cookie(l.verifierCookie(), verifier, 600))
		cfg.authorize(w, r, l, state, verifier)
	}
}

func (cfg Config) callback(l *Login) handler {
	return func(ctx modkit.Context, w http.ResponseWriter, r *http.Request) {
		privateResponse(w)
		q := r.URL.Query()
		if cfg.GoogleBroker && l.Name == "google" && strings.HasPrefix(q.Get("state"), "broker.") {
			cfg.brokerCallback(ctx, w, r, l)
			return
		}
		cookie, err := r.Cookie(l.verifierCookie())
		if err != nil || len(q.Get("state")) != 43 || len(cookie.Value) != 43 {
			w.WriteHeader(400)
			return
		}
		next, err := one[string](ctx, "finish", args{"proof": hash(l.Name + "." + q.Get("state") + "." + cookie.Value)})
		if err != nil {
			w.WriteHeader(400)
			return
		}
		http.SetCookie(w, cfg.cookie(l.verifierCookie(), "", -1))
		if q.Get("code") == "" || q.Has("error") {
			w.WriteHeader(403)
			return
		}
		who, err := l.exchange(ctx, q.Get("code"), cookie.Value, cfg.redirect(l))
		if err != nil {
			w.WriteHeader(403)
			return
		}
		person, err := cfg.signIn(ctx, l.Name, who)
		if err != nil {
			w.WriteHeader(403)
			return
		}
		const ttl = 30 * 86400
		session, err := issue(ctx, person, "session", l.Name, "cdu_", ttl)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		http.SetCookie(w, cfg.cookie(SessionCookie, session.Token, ttl))
		http.Redirect(w, r, next, 302)
	}
}

func (cfg Config) signIn(ctx modkit.Context, provider string, who identity) (string, error) {
	email := strings.ToLower(strings.TrimSpace(who.email))
	if email == "" || strings.TrimSpace(who.subject) == "" {
		return "", denied
	}
	name := strings.TrimSpace(who.name)
	if name == "" {
		name, _, _ = strings.Cut(email, "@")
	}
	type account struct {
		Person string `json:"person_id"`
	}
	rows, err := storage.Query[account](ctx, "lookup", args{"provider": provider, "subject": who.subject, "email": email})
	if err != nil {
		return "", err
	}
	link := args{"email": email, provider: who.subject}
	if len(rows) > 0 {
		id := rows[0].Person
		link["person"] = id
		if _, err := writeEmail[string](ctx, "link", link, denied); err != nil {
			return "", err
		}
		_, err := people.Update(ctx, people.UpdateInput{ID: id, Name: &name, Email: &email, AvatarURL: &who.avatar})
		return id, err
	}
	owners, err := storage.Query[bool](ctx, "initialized", args{})
	if err != nil {
		return "", err
	}
	first := len(owners) == 0
	if first && cfg.OwnerEmail != "" && !strings.EqualFold(email, strings.TrimSpace(cfg.OwnerEmail)) {
		return "", denied
	}
	in := people.CreateInput{Name: name, Email: email, AvatarURL: who.avatar}
	closed := !first && !cfg.AllowSignup
	type reservation struct {
		Person     string `json:"person"`
		Invitation string `json:"invitation"`
	}
	reserved, err := storage.Query[reservation](ctx, "reserve", args{"provider": provider, "subject": who.subject, "email": email, "closed": closed})
	if err != nil {
		return "", err
	}
	in.ImportedOnly = len(reserved) == 0
	if !in.ImportedOnly {
		in.SignupID = reserved[0].Person
		if closed {
			link["invitation"] = reserved[0].Invitation
		}
	}
	p, err := people.Create(ctx, in)
	if err != nil {
		return "", err
	}
	link["owner"] = first
	link["person"] = p.ID
	return writeEmail[string](ctx, "signup", link, denied)
}
