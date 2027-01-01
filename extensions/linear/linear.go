// Package linear connects a Linear organization via GraphQL.
package linear

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensions"
	"contextdrop.dev/context-drop/extensions/api"
	"contextdrop.dev/context-drop/extensions/internal/bridge"
	linear "contextdrop.dev/context-drop/extensions/linear/api"
	"contextdrop.dev/context-drop/modkit"
)

func Mod(c extensions.Config) modkit.Definition { return bridge.Mod(linear.Name, c, provider{}) }
func Migrations() []string                      { return bridge.Migrations() }
func Statements() map[string]string             { return bridge.Statements() }

// ModWithIssueUpdates additionally exposes the separately permissioned issue editor.
func ModWithIssueUpdates(c extensions.Config) modkit.Definition {
	return bridge.Mod(linear.Name, c, provider{updates: true})
}

type provider struct{ updates bool }

func (provider) Authorize(q url.Values) {
	q.Set("scope", "read,write")
	q.Set("actor", "app")
	q.Set("prompt", "consent")
}

func graphql(ctx context.Context, c bridge.Client, token, query string, vars any, out any) error {
	var response struct {
		Data   json.RawMessage
		Errors []json.RawMessage
	}
	if c.JSON(ctx, token, "", map[string]any{"query": query, "variables": vars}, &response) != nil || len(response.Errors) > 0 || json.Unmarshal(response.Data, out) != nil {
		return bridge.ErrProvider
	}
	return nil
}

func (provider) Install(ctx context.Context, c bridge.Client, x bridge.Exchange, _ url.Values) (bridge.Grant, error) {
	var data struct{ Viewer, Organization struct{ ID string } }
	err := graphql(ctx, c, x.Access, `query { viewer { id } organization { id } }`, nil, &data)
	if err != nil || data.Viewer.ID == "" {
		return bridge.Grant{}, bridge.ErrProvider
	}
	return bridge.Grant{Account: data.Organization.ID, Bot: data.Viewer.ID, Token: x.Token}, nil
}

func (provider) Read(ctx context.Context, c bridge.Client, g bridge.Grant, target string) (api.Item, error) {
	var data struct {
		Issue struct{ ID, Title, URL string }
	}
	err := graphql(ctx, c, g.Access, `query($id:String!){ issue(id:$id){ id title url } }`, map[string]string{"id": target}, &data)
	if err != nil || data.Issue.ID == "" {
		return api.Item{}, bridge.ErrProvider
	}
	return api.Item{ID: data.Issue.ID, Text: data.Issue.Title, URL: data.Issue.URL}, nil
}

func (p provider) Send(ctx context.Context, c bridge.Client, g bridge.Grant, m api.Message) (api.Receipt, error) {
	issue, err := p.Read(ctx, c, g, m.Target)
	if err != nil {
		return api.Receipt{}, err
	}
	input := map[string]string{"issueId": issue.ID, "body": m.Text}
	if m.Thread != "" {
		input["parentId"] = m.Thread
	}
	var data struct {
		CommentCreate struct {
			Success bool
			Comment struct{ ID string }
		}
	}
	err = graphql(ctx, c, g.Access, `mutation($input:CommentCreateInput!){ commentCreate(input:$input){ success comment { id } } }`, map[string]any{"input": input}, &data)
	if err != nil || !data.CommentCreate.Success || data.CommentCreate.Comment.ID == "" {
		return api.Receipt{}, bridge.ErrProvider
	}
	return api.Receipt{ID: data.CommentCreate.Comment.ID}, nil
}

func (provider) Event(secret string, h http.Header, raw []byte) (bridge.Event, error) {
	var e struct {
		WebhookTimestamp             int64
		Type, Action, OrganizationID string
		Actor                        struct{ ID string }
		Data                         struct{ ID, IssueID, Body, ParentID, UserID string }
	}
	if !bridge.Verify(secret, h.Get("Linear-Signature"), raw) || json.Unmarshal(raw, &e) != nil || !bridge.Fresh(time.UnixMilli(e.WebhookTimestamp), time.Minute) {
		return bridge.Event{}, bridge.ErrProvider
	}
	if e.Type != "Comment" || e.Action != "create" {
		return bridge.Event{Ignore: true}, nil
	}
	d := e.Data
	if d.ID == "" || d.IssueID == "" {
		return bridge.Event{}, bridge.ErrProvider
	}
	if d.ParentID == "" {
		d.ParentID = d.ID
	}
	if d.UserID == "" {
		d.UserID = e.Actor.ID
	}
	return bridge.Event{Incoming: extensions.Incoming{Account: e.OrganizationID, Kind: e.Type, Sender: d.UserID, Target: d.IssueID, Thread: d.ParentID, Text: d.Body, Delivery: d.ID}}, nil
}

func (p provider) Tools(b *bridge.Bridge) map[string]modkit.Method {
	methods := map[string]modkit.Method{
		"details": bridge.ReadTool(b, "Read one Linear issue and its latest comments", details),
		"search":  bridge.ReadTool(b, "Search issues in the exact Linear account from status, 20 at a time", search),
	}
	if p.updates {
		methods["update_issue"] = bridge.Tool(b, "Replace title or description on one issue UUID in the specified account; requires confirm=true", updateIssue)
	}
	return methods
}

func details(ctx context.Context, c bridge.Client, g bridge.Grant, in api.Target) (linear.Details, error) {
	if strings.TrimSpace(in.Target) == "" {
		return linear.Details{}, bridge.ErrProvider
	}
	var data struct {
		Issue struct {
			ID, Title, Description, URL string
			Comments                    struct{ Nodes []linear.Comment }
		}
	}
	const query = `query($id:String!){ issue(id:$id){ id title description url comments(last:20){nodes{id body}} } }`
	err := graphql(ctx, c, g.Access, query, map[string]string{"id": in.Target}, &data)
	i := data.Issue
	if err != nil || i.ID == "" {
		return linear.Details{}, bridge.ErrProvider
	}
	return linear.Details{ID: i.ID, Title: i.Title, Description: i.Description, URL: i.URL, Comments: i.Comments.Nodes}, nil
}
