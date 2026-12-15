package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

const Name = "github"

type Ext struct {
	App           App
	WebhookSecret string `json:"-"`
	wake          chan struct{}
	// API overrides GitHub's REST API base URL (empty means https://api.github.com).
	API string
	// AgentScope checks current repository grants and, on direct calls, the named tool.
	AgentScope  func(org, machine, host, tool string) ([]string, error)
	host        extensionapi.Host
	base, login string
	mu          sync.Mutex
	tokens      map[tokenKey]cachedToken
}
type install struct {
	ID           int64  `json:"installation_id,omitempty"`
	PAT          string `json:"pat_sealed,omitempty"`
	Organization bool   `json:"organization,omitempty"`
	Account, By  string
	Since        time.Time
}

func (e *Ext) Name() string           { return Name }
func (e *Ext) Capabilities() []string { return []string{"github:read", "github:write"} }
func (e *Ext) Owns(string) bool       { return false }
func (e *Ext) Send(context.Context, extensionapi.Caller, string, string, string, string) (pool.SendResult, *pool.Error) {
	return pool.SendResult{}, pool.Errorf("unsupported", "use a named GitHub tool")
}
func (e *Ext) Public(m *http.ServeMux) {
	if e.host != nil {
		m.HandleFunc("GET /v1/github/oauth", e.callback)
		if e.WebhookSecret != "" {
			m.HandleFunc("POST /v1/github/webhook", e.webhook)
		}
	}
}
func (e *Ext) Register(m *http.ServeMux, h extensionapi.Host) error {
	if err := e.App.Validate(); err != nil {
		return err
	}
	e.host = h
	e.wake = make(chan struct{}, 1)
	e.tokens = make(map[tokenKey]cachedToken)
	if e.base == "" {
		if e.API != "" {
			e.base = strings.TrimRight(e.API, "/")
		} else {
			e.base = apiBase
		}
	}
	if e.login == "" {
		e.login = "https://github.com"
	}
	e.Public(m)
	m.HandleFunc("POST /v1/{org}/github/install", h.Authed(e.handleInstall))
	m.HandleFunc("POST /v1/{org}/github/status", h.Authed(func(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
		if extensionapi.MachinesOnly(w, c) {
			extensionapi.WriteJSON(w, 200, struct {
				extensionapi.Summary
				AppAvailable bool `json:"app_available"`
			}{e.Summary(r.Context(), c.Org), e.App.Slug != ""})
		}
	}))
	m.HandleFunc("POST /v1/{org}/github/uninstall", h.Authed(func(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
		if !extensionapi.MachinesOnly(w, c) || !h.Approved(w, r, c, "github.disconnect", "") {
			return
		}
		if _, err := e.Disconnect(r.Context(), c.Org); err != nil {
			fail(w, err)
			return
		}
		h.Connection(r, c.Org, c.Machine, "GitHub", "", false)
		extensionapi.WriteJSON(w, 200, map[string]bool{"ok": true})
	}))
	m.HandleFunc("GET /api/github/repos", h.Web(func(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
		i, err := e.load(c.Org)
		if err != nil {
			fail(w, err)
			return
		}
		names := []string{}
		if i.Account != "" {
			client, err := e.client(r.Context(), c.Org, i)
			if err == nil {
				names, err = client.catalog(r.Context(), i.ID != 0)
			}
			if err != nil {
				fail(w, err)
				return
			}
		}
		extensionapi.WriteJSON(w, 200, map[string]any{"connected": i.Account != "", "app": i.ID != 0, "repos": names})
	}))
	for _, tool := range slices.Concat(Reads, Writes) {
		m.HandleFunc("POST /v1/{org}/github/"+tool, h.Authed(func(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
			e.handleTool(w, r, c, tool)
		}))
	}
	return nil
}

// HandleMethod implements extensionapi.MethodHandler.
func (e *Ext) HandleMethod(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, method string) bool {
	if !slices.Contains(Reads, method) && !slices.Contains(Writes, method) {
		return false
	}
	e.handleTool(w, r, c, method)
	return true
}

func (e *Ext) handleTool(w http.ResponseWriter, r *http.Request, c extensionapi.Caller, tool string) {
	write := slices.Contains(Writes, tool)
	if write {
		if !extensionapi.Allowed(w, c, "github:write") {
			return
		}
	} else if !c.May("github:read") && !c.May("github") {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("mod %s needs %q in its can list", c.Mod, "github:read"))
		return
	}
	var in Input
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	machine := c.Machine
	if c.Mod != "" {
		machine = c.OriginMachine
	}
	scope := []string{"*"}
	if pool.IsAgentMachine(machine) {
		var err error
		directTool := ""
		if c.Mod == "" {
			directTool = "github_" + tool
		}
		if e.AgentScope != nil {
			scope, err = e.AgentScope(c.Org, machine, c.OriginHost, directTool)
		} else {
			scope, err = e.host.AgentRepoScope(c.Org, machine, c.OriginHost, directTool)
		}
		if err != nil {
			fail(w, pool.Errorf("forbidden", "agent GitHub tool or repository grant unavailable"))
			return
		}
	} else if write && c.Mod == "" {
		fail(w, pool.Errorf("forbidden", "GitHub writes require a persistent agent or a write-capable Mod"))
		return
	}
	out, err := e.execute(r.Context(), c.Org, scope, tool, in)
	if err != nil {
		fail(w, err)
		return
	}
	extensionapi.WriteJSON(w, 200, out)
}
func (a App) Validate() error {
	if a == (App{}) {
		return nil
	}
	if a.ClientID == "" || a.ClientSecret == "" || a.Slug == "" {
		return errors.New("configure the GitHub App slug, client ID, client secret and PEM private key together")
	}
	_, err := a.key()
	return err
}
func fail(w http.ResponseWriter, err error) {
	var p *pool.Error
	if errors.As(err, &p) {
		extensionapi.Fail(w, p)
		return
	}
	extensionapi.WriteError(w, 422, "github", err.Error())
}
func (e *Ext) load(org string) (install, error) {
	var i install
	_, err := e.host.Get(Name, org, &i)
	return i, err
}
func (e *Ext) Connected(org string) (connected, app bool) {
	if e == nil || e.host == nil {
		return false, false
	}
	i, err := e.load(org)
	return err == nil && i.Account != "", err == nil && i.ID != 0
}
func (e *Ext) client(ctx context.Context, org string, i install) (apiClient, error) {
	var tok string
	var err error
	switch {
	case i.ID != 0:
		holder, ok, lookupErr := e.host.Owner(Name, strconv.FormatInt(i.ID, 10))
		if lookupErr != nil {
			return apiClient{}, lookupErr
		}
		if !ok || holder != org {
			return apiClient{}, errors.New("GitHub installation is no longer linked to this org")
		}
		tok, err = e.mint(ctx, org, i, "", nil, "read")
	case i.PAT != "":
		tok, err = e.host.Unseal(i.PAT)
	default:
		err = errors.New("the org has not connected GitHub")
	}
	return apiClient{e.base, tok}, err
}
func (e *Ext) save(ctx context.Context, org string, next install) error {
	key := strconv.FormatInt(next.ID, 10)
	if next.ID != 0 {
		if err := e.host.Claim(Name, key, org); err != nil {
			return err
		}
	}
	var cur install
	var old int64
	err := e.host.Update(ctx, Name, org, &cur, func() error { old = cur.ID; cur = next; return nil })
	if err != nil {
		if next.ID != 0 {
			if saved, rerr := e.load(org); rerr == nil && saved.ID != next.ID {
				_ = e.host.Release(Name, key, org)
			}
		}
		return err
	}
	if old != 0 && old != next.ID {
		if err = e.host.Release(Name, strconv.FormatInt(old, 10), org); err != nil {
			return err
		}
	}
	e.invalidate(org, "")
	return nil
}
func (e *Ext) Disconnect(ctx context.Context, org string) (bool, error) {
	i, err := e.load(org)
	if err != nil || i.Account == "" {
		return false, err
	}
	return true, e.save(ctx, org, install{})
}
func (e *Ext) SetupForm(ctx context.Context, org, by string, values map[string]string) error {
	pat := strings.TrimSpace(values["token"])
	if !strings.HasPrefix(pat, "github_pat_") {
		return errors.New("give a fine-grained GitHub personal access token")
	}
	c := apiClient{e.base, pat}
	var me struct{ Login string }
	if err := c.get(ctx, "/user", &me); err != nil || me.Login == "" {
		return errors.New("GitHub refused the fine-grained token")
	}
	if _, err := c.catalog(ctx, false); err != nil {
		return err
	}
	sealed, err := e.host.Seal(pat)
	if err != nil {
		return err
	}
	return e.save(ctx, org, install{PAT: sealed, Account: me.Login, By: by, Since: time.Now().UTC()})
}
func (e *Ext) handleInstall(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct{ Token string }
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if !e.host.Approved(w, r, c, "github.connect", in.Token) {
		return
	}
	if in.Token != "" {
		if err := e.SetupForm(r.Context(), c.Org, c.Machine, map[string]string{"token": in.Token}); err != nil {
			fail(w, err)
			return
		}
		e.host.Connection(r, c.Org, c.Machine, "GitHub", "", true)
		extensionapi.WriteJSON(w, 200, map[string]bool{"connected": true})
		return
	}
	state, err := extensionapi.SealState(e.host, time.Now().Add(15*time.Minute), "github.install", c.Org, c.Machine)
	if err != nil {
		fail(w, err)
		return
	}
	link, ok := e.ConnectURL(c.Org, state)
	if !ok {
		extensionapi.WriteError(w, 400, "bad_request", "this server has no GitHub App; use a fine-grained token")
		return
	}
	extensionapi.WriteJSON(w, 200, map[string]string{"url": link})
}

// NormalizeRepo implements extensionapi.RepoProvider.
func (e *Ext) NormalizeRepo(raw string) (string, error) { return RepoName(raw) }

func (e *Ext) Summary(_ context.Context, org string) extensionapi.Summary {
	i, _ := e.load(org)
	s := extensionapi.Summary{
		Title:         "GitHub",
		Icon:          "github",
		Docs:          "github",
		Order:         3,
		Connected:     i.Account != "",
		Since:         i.Since,
		By:            i.By,
		Connect:       e.App.Slug != "" && i.ID == 0,
		ConnectLabel:  "Install GitHub App",
		Setup:         "cdrop github install",
		FormTitle:     "Use a Fine-Grained Token Instead",
		FormRefreshes: true,
		ReposEndpoint: "github/repos",
	}
	if !s.Connected {
		s.Form = []extensionapi.Field{{Name: "token", Label: "Fine-Grained Token", Secret: true, Hint: "github_pat_..."}}
		s.FormLink = "https://github.com/settings/personal-access-tokens/new"
		s.FormNote = "Give the token read access to the repositories agents may use."
		return s
	}
	if i.ID != 0 {
		s.Setup = ""
		s.Detail = i.Account + " · GitHub App"
		s.Link = fmt.Sprintf("https://github.com/settings/installations/%d", i.ID)
		if i.Organization {
			s.Link = fmt.Sprintf("https://github.com/organizations/%s/settings/installations/%d", url.PathEscape(i.Account), i.ID)
		}
		s.LinkText = "Configure on GitHub"
	} else {
		s.Detail = i.Account + " · Fine-Grained Token"
		s.SetupNote = "A read-only clone on an agent's computer needs the GitHub App."
		if !s.Connect {
			s.Setup = ""
		}
	}
	return s
}
func (e *Ext) execute(ctx context.Context, org string, scope []string, tool string, in Input) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	n, err := RepoName(in.Repo)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(scope, "*") && !slices.Contains(scope, n) {
		return nil, pool.Errorf("forbidden", "%s is outside the attached repositories", n)
	}
	i, err := e.load(org)
	if err != nil {
		return nil, err
	}
	c, err := e.client(ctx, org, i)
	if err != nil {
		return nil, err
	}
	catalog, err := c.catalog(ctx, i.ID != 0)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(catalog, n) {
		return nil, pool.Errorf("forbidden", "%s is outside the GitHub connection", n)
	}
	in.Repo = n
	if slices.Contains(Writes, tool) {
		if i.ID != 0 {
			c.token, err = e.mint(ctx, org, i, "", []string{n}, tool)
			if err != nil {
				return nil, err
			}
		}
		return c.write(ctx, tool, in)
	}
	return c.run(ctx, tool, in, i.ID == 0)
}
