package github

import (
	"cmp"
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

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

const Name = "github"

type Ext struct {
	App App
	// API overrides GitHub's REST API base URL (empty means https://api.github.com).
	API string
	// AgentScope checks current repository grants and, on direct calls, the named tool.
	AgentScope  func(org, machine, host, tool string) ([]string, error)
	host        sdk.Host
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
func (e *Ext) Send(context.Context, sdk.Caller, string, string, string, string) (agentapi.SendResult, *agentapi.Error) {
	return agentapi.SendResult{}, agentapi.Errorf("unsupported", "use a named GitHub tool")
}
func (e *Ext) Public(m *http.ServeMux) {
	if e.host != nil {
		m.HandleFunc("GET /v1/github/oauth", e.callback)
	}
}
func (e *Ext) Register(m *http.ServeMux, h sdk.Host) error {
	if err := e.App.Validate(); err != nil {
		return err
	}
	e.host = h
	e.tokens = make(map[tokenKey]cachedToken)
	e.base = cmp.Or(e.base, strings.TrimRight(e.API, "/"), apiBase)
	e.login = cmp.Or(e.login, "https://github.com")
	e.Public(m)
	m.HandleFunc("GET /api/github/repos", h.Web(func(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
		catalog, err := e.RepoCatalog(r.Context(), c.Org)
		if err != nil {
			fail(w, err)
			return
		}
		sdk.WriteJSON(w, 200, catalog)
	}))
	return nil
}

// HandleMethod implements sdk.MethodHandler.
func (e *Ext) HandleMethod(w http.ResponseWriter, r *http.Request, c sdk.Caller, method string) bool {
	if !slices.Contains(Reads, method) && !slices.Contains(Writes, method) {
		return false
	}
	e.handleTool(w, r, c, method)
	return true
}

func (e *Ext) handleTool(w http.ResponseWriter, r *http.Request, c sdk.Caller, tool string) {
	var in Input
	if !sdk.Decode(w, r, &in) {
		return
	}
	out, err := e.call(r.Context(), c, tool, in)
	if err != nil {
		fail(w, err)
		return
	}
	sdk.WriteJSON(w, 200, out)
}

// call runs a tool for c, once it has checked that c may use it, and on which repositories.
func (e *Ext) call(ctx context.Context, c sdk.Caller, tool string, in Input) (any, error) {
	write := slices.Contains(Writes, tool)
	if write && !c.May("github:write") {
		return nil, agentapi.Errorf("forbidden", "mod %s needs %q in its can list", c.Mod, "github:write")
	}
	// "github" is what mods deployed before writes were added have for "github:read".
	if !write && !c.May("github:read") && !c.May("github") {
		return nil, agentapi.Errorf("forbidden", "mod %s needs %q in its can list", c.Mod, "github:read")
	}
	machine, directTool := c.Machine, "github_"+tool
	if c.Mod != "" {
		machine, directTool = c.OriginMachine, ""
	}
	scope := []string{"*"}
	if agentapi.IsAgentMachine(machine) {
		agentScope := e.host.AgentRepoScope
		if e.AgentScope != nil {
			agentScope = e.AgentScope
		}
		var err error
		if scope, err = agentScope(c.Org, machine, c.OriginHost, directTool); err != nil {
			return nil, agentapi.Errorf("forbidden", "agent GitHub tool or repository grant unavailable")
		}
	} else if write && c.Mod == "" {
		return nil, agentapi.Errorf("forbidden", "GitHub writes require a hire or a write-capable Mod")
	}
	return e.executeFor(ctx, c, scope, tool, in)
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
	var p *agentapi.Error
	if errors.As(err, &p) {
		sdk.Fail(w, p)
		return
	}
	sdk.WriteError(w, 422, "github", err.Error())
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

// NormalizeRepo implements sdk.RepoProvider.
func (e *Ext) NormalizeRepo(raw string) (string, error) { return RepoName(raw) }

func (e *Ext) RepoCatalog(ctx context.Context, org string) (sdk.RepoCatalog, error) {
	i, err := e.load(org)
	if err != nil {
		return sdk.RepoCatalog{}, err
	}
	out := sdk.RepoCatalog{Connected: i.Account != "", App: i.ID != 0, Repos: []string{}, BaseURL: "https://github.com/"}
	if !out.Connected {
		return out, nil
	}
	client, err := e.client(ctx, org, i)
	if err != nil {
		return sdk.RepoCatalog{}, err
	}
	out.Repos, err = client.catalog(ctx, out.App)
	return out, err
}

func (e *Ext) Summary(_ context.Context, org string) sdk.Summary {
	i, _ := e.load(org)
	s := sdk.Summary{
		Title:        "GitHub",
		Icon:         "github",
		Docs:         "github",
		Order:        3,
		Connected:    i.Account != "",
		Since:        i.Since,
		By:           i.By,
		Connect:      e.App.Slug != "" && i.ID == 0,
		ConnectLabel: "Connect GitHub",
		Setup:        "cdrop github install",
	}
	if !s.Connected {
		if !s.Connect {
			s.Setup = ""
			s.Detail = "GitHub App unavailable. Ask the server administrator to configure it."
		}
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
		s.ConnectLabel = "Switch to GitHub App"
		s.SetupNote = "A read-only clone on an agent's computer needs the GitHub App."
		if !s.Connect {
			s.Setup = ""
		}
	}
	return s
}
func (e *Ext) execute(ctx context.Context, org string, scope []string, tool string, in Input) (any, error) {
	return e.executeFor(ctx, sdk.Caller{Org: org}, scope, tool, in)
}

func (e *Ext) executeFor(ctx context.Context, caller sdk.Caller, scope []string, tool string, in Input) (any, error) {
	org := caller.Org
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	n, err := RepoName(in.Repo)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(scope, "*") && !slices.Contains(scope, n) {
		return nil, agentapi.Errorf("forbidden", "%s is outside the attached repositories", n)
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
		return nil, agentapi.Errorf("forbidden", "%s is outside the GitHub connection", n)
	}
	in.Repo = n
	if slices.Contains(Writes, tool) {
		if i.ID != 0 {
			c.token, err = e.mint(ctx, org, i, "", []string{n}, tool)
			if err != nil {
				return nil, err
			}
		}
		out, err := c.write(ctx, tool, in)
		if err == nil && caller.Mod == "" && caller.OriginHost != "" && agentapi.IsAgentMachine(caller.Machine) {
			if item, ok := out.(changedItem); ok && tool == "issue" {
				in.Issue = item.Number
			}
			e.recordWork(ctx, caller, i, tool, in)
		}
		return out, err
	}
	return c.run(ctx, tool, in, i.ID == 0)
}
