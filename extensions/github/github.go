// Package github connects an organization to a GitHub App installation.
package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"contextdrop.dev/context-drop/extensions"
	"contextdrop.dev/context-drop/extensions/api"
	github "contextdrop.dev/context-drop/extensions/github/api"
	"contextdrop.dev/context-drop/extensions/internal/bridge"
	"contextdrop.dev/context-drop/modkit"
)

// AppJWT supplies a short-lived app bearer from the distribution's signer.
type AppJWT func(context.Context) (string, error)

func Mod(c extensions.Config, sign AppJWT) modkit.Definition {
	d := bridge.Mod(github.Name, c, provider{sign})
	if sign == nil {
		d.Start = func(context.Context) error { return bridge.ErrProvider }
	}
	return d
}
func Migrations() []string          { return bridge.Migrations() }
func Statements() map[string]string { return bridge.Statements() }

type provider struct{ sign AppJWT }

func (provider) Authorize(q url.Values) {
	// GitHub App installation URLs use the callback registered with the app.
	q.Del("client_id")
	q.Del("redirect_uri")
	q.Del("response_type")
}

func (p provider) Install(ctx context.Context, c bridge.Client, x bridge.Exchange, q url.Values) (bridge.Grant, error) {
	id := q.Get("installation_id")
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != id {
		return bridge.Grant{}, bridge.ErrProvider
	}
	jwt, err := p.sign(ctx)
	if err != nil || jwt == "" {
		return bridge.Grant{}, bridge.ErrProvider
	}
	var inst struct {
		Account   struct{ Type, Login string }
		Suspended *string `json:"suspended_at"`
	}
	if c.JSON(ctx, jwt, "/app/installations/"+id, nil, &inst) != nil || inst.Suspended != nil || inst.Account.Login == "" {
		return bridge.Grant{}, bridge.ErrProvider
	}
	if c.JSON(ctx, x.Access, "/user/installations/"+id+"/repositories?per_page=1", nil, &struct{}{}) != nil {
		return bridge.Grant{}, bridge.ErrProvider
	}
	login := inst.Account.Login
	switch inst.Account.Type {
	case "User":
		var user struct{ Login string }
		if c.JSON(ctx, x.Access, "/user", nil, &user) != nil || !strings.EqualFold(login, user.Login) {
			return bridge.Grant{}, bridge.ErrProvider
		}
	case "Organization":
		var member struct{ Role, State string }
		if c.JSON(ctx, x.Access, "/user/memberships/orgs/"+url.PathEscape(login), nil, &member) != nil || member.Role != "admin" || member.State != "active" {
			return bridge.Grant{}, bridge.ErrProvider
		}
	default:
		return bridge.Grant{}, bridge.ErrProvider
	}
	// Neither the OAuth user token nor a minted installation token is persisted.
	return bridge.Grant{Account: id, Installation: login}, nil
}

var targetPattern = regexp.MustCompile(`^([A-Za-z0-9-]+)/([A-Za-z0-9_.-]+)#([1-9][0-9]*)$`)

func (p provider) issue(ctx context.Context, c bridge.Client, g bridge.Grant, target string, write bool) (string, string, error) {
	parts := targetPattern.FindStringSubmatch(target)
	if parts == nil || !strings.EqualFold(parts[1], g.Installation) || parts[2] == "." || parts[2] == ".." {
		return "", "", bridge.ErrProvider
	}
	access := "read"
	if write {
		access = "write"
	}
	token, root, err := p.repo(ctx, c, g, parts[1]+"/"+parts[2], map[string]string{"issues": access})
	return token, root + "/issues/" + parts[3], err
}

func (p provider) repo(ctx context.Context, c bridge.Client, g bridge.Grant, target string, permissions map[string]string) (string, string, error) {
	parts := targetPattern.FindStringSubmatch(target + "#1")
	if parts == nil || !strings.EqualFold(parts[1], g.Installation) || parts[2] == "." || parts[2] == ".." {
		return "", "", bridge.ErrProvider
	}
	jwt, err := p.sign(ctx)
	if err != nil || jwt == "" {
		return "", "", bridge.ErrProvider
	}
	args := map[string]any{"repositories": []string{parts[2]}, "permissions": permissions}
	var out struct{ Token string }
	if c.JSON(ctx, jwt, "/app/installations/"+g.Account+"/access_tokens", args, &out) != nil || out.Token == "" {
		return "", "", bridge.ErrProvider
	}
	return out.Token, "/repos/" + target, nil
}

func (p provider) Read(ctx context.Context, c bridge.Client, g bridge.Grant, target string) (api.Item, error) {
	token, path, err := p.issue(ctx, c, g, target, false)
	var out struct {
		ID    int64
		Title string
		URL   string `json:"html_url"`
	}
	if err != nil || c.JSON(ctx, token, path, nil, &out) != nil || out.ID <= 0 {
		return api.Item{}, bridge.ErrProvider
	}
	return api.Item{ID: strconv.FormatInt(out.ID, 10), Text: out.Title, URL: out.URL}, nil
}
func (p provider) Send(ctx context.Context, c bridge.Client, g bridge.Grant, m api.Message) (api.Receipt, error) {
	token, path, err := p.issue(ctx, c, g, m.Target, true)
	var out struct{ ID int64 }
	if err != nil || c.JSON(ctx, token, path+"/comments", map[string]string{"body": m.Text}, &out) != nil || out.ID <= 0 {
		return api.Receipt{}, bridge.ErrProvider
	}
	return api.Receipt{ID: strconv.FormatInt(out.ID, 10)}, nil
}
func (provider) Event(secret string, h http.Header, raw []byte) (bridge.Event, error) {
	sig, ok := strings.CutPrefix(h.Get("X-Hub-Signature-256"), "sha256=")
	if !ok || !bridge.Verify(secret, sig, raw) {
		return bridge.Event{}, bridge.ErrProvider
	}
	var e struct {
		Installation struct{ ID int64 }
		Repository   struct {
			ID   int64
			Name string `json:"full_name"`
		}
		Sender struct{ Login, Type string }
		Action string
		Issue  struct {
			Number int
			Title  string
		}
		Comment struct{ Body string }
		PR      struct {
			Number     int
			Title      string
			Merged     bool
			Base, Head struct{ Ref string }
		} `json:"pull_request"`
		Check struct {
			Name, Conclusion string
			Pulls            []struct {
				Number int
				Base   struct {
					Ref  string
					Repo struct{ ID int64 }
				}
				Head struct{ Ref string }
			} `json:"pull_requests"`
		} `json:"check_run"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return bridge.Event{}, bridge.ErrProvider
	}
	kind := h.Get("X-GitHub-Event")
	n, text := e.Issue.Number, e.Issue.Title
	var thread string
	switch kind {
	case "issue_comment":
		if e.Action != "created" || e.Sender.Type == "Bot" {
			return bridge.Event{Ignore: true}, nil
		}
		text = e.Comment.Body
	case "issues":
	case "pull_request":
		n, text = e.PR.Number, e.PR.Title
		if e.Action == "merged" {
			return bridge.Event{}, bridge.ErrProvider
		}
		thread = github.BranchThread(e.PR.Base.Ref, e.PR.Head.Ref)
		if e.Action == "closed" && e.PR.Merged {
			e.Action = "merged"
		}
	case "check_run":
		if e.Action != "completed" || len(e.Check.Pulls) != 1 || e.Repository.ID <= 0 || e.Check.Pulls[0].Base.Repo.ID != e.Repository.ID || e.Check.Conclusion == "" {
			return bridge.Event{Ignore: true}, nil
		}
		pull := e.Check.Pulls[0]
		thread = github.BranchThread(pull.Base.Ref, pull.Head.Ref)
		n, text = pull.Number, e.Check.Name+": "+e.Check.Conclusion
	default:
		return bridge.Event{Ignore: true}, nil
	}
	target := e.Repository.Name + "#" + strconv.Itoa(n)
	if !targetPattern.MatchString(target) || e.Installation.ID <= 0 || e.Action == "" {
		return bridge.Event{}, bridge.ErrProvider
	}
	return bridge.Event{Incoming: extensions.Incoming{Account: strconv.FormatInt(e.Installation.ID, 10), Kind: kind + "." + e.Action, Sender: e.Sender.Login, Target: target, Thread: thread, Text: text}}, nil
}
