package linear

import (
	"context"
	"regexp"
	"strings"

	"contextdrop.dev/context-drop/extensions/api"
	"contextdrop.dev/context-drop/extensions/internal/bridge"
	linear "contextdrop.dev/context-drop/extensions/linear/api"
)

var issueUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func search(ctx context.Context, c bridge.Client, g bridge.Grant, in linear.SearchInput) (linear.SearchResult, error) {
	if in.Account == "" || strings.TrimSpace(in.Query) == "" || len(in.Query) > 512 || len(in.Cursor) > 1024 {
		return linear.SearchResult{}, bridge.ErrProvider
	}
	const query = `query($term:String!, $after:String) {
  organization { id }
  searchIssues(term:$term, first:20, after:$after) {
   nodes { id identifier title url }
   pageInfo { hasNextPage endCursor }
  }
 }`
	vars := map[string]string{"term": in.Query}
	if in.Cursor != "" {
		vars["after"] = in.Cursor
	}
	var data struct {
		Organization struct{ ID string }
		SearchIssues struct {
			Nodes    []linear.Issue
			PageInfo struct {
				HasNextPage bool
				EndCursor   string
			}
		}
	}
	err := graphql(ctx, c, g.Access, query, vars, &data)
	page := data.SearchIssues
	if err != nil || data.Organization.ID != g.Account || page.Nodes == nil || len(page.Nodes) > 20 {
		return linear.SearchResult{}, bridge.ErrProvider
	}
	for _, issue := range page.Nodes {
		if !issueUUID.MatchString(issue.ID) {
			return linear.SearchResult{}, bridge.ErrProvider
		}
	}
	result := linear.SearchResult{Issues: page.Nodes}
	if page.PageInfo.HasNextPage {
		next := page.PageInfo.EndCursor
		if next == "" || next == in.Cursor || len(next) > 1024 {
			return linear.SearchResult{}, bridge.ErrProvider
		}
		result.Cursor = next
	}
	return result, nil
}

func updateIssue(ctx context.Context, c bridge.Client, g bridge.Grant, in linear.UpdateIssueInput) (api.Receipt, error) {
	if in.Account == "" || !in.Confirm || !issueUUID.MatchString(in.Target) || (in.Title == nil && in.Description == nil) {
		return api.Receipt{}, bridge.ErrProvider
	}
	input := map[string]string{}
	if in.Title != nil {
		if strings.TrimSpace(*in.Title) == "" || len(*in.Title) > 255 {
			return api.Receipt{}, bridge.ErrProvider
		}
		input["title"] = *in.Title
	}
	if in.Description != nil {
		if len(*in.Description) > 65536 {
			return api.Receipt{}, bridge.ErrProvider
		}
		input["description"] = *in.Description
	}
	// Check both the token's current organization and the canonical issue ID
	// before writing. Never resolve a human-readable key to a mutation target.
	const check = `query($id:String!) { organization { id } issue(id:$id) { id } }`
	var current struct{ Organization, Issue struct{ ID string } }
	vars := map[string]any{"id": in.Target}
	if graphql(ctx, c, g.Access, check, vars, &current) != nil || current.Organization.ID != g.Account || current.Issue.ID != in.Target {
		return api.Receipt{}, bridge.ErrProvider
	}
	const mutation = `mutation($id:String!, $input:IssueUpdateInput!) {
  issueUpdate(id:$id, input:$input) { success issue { id } }
 }`
	vars["input"] = input
	var data struct {
		IssueUpdate struct {
			Success bool
			Issue   struct{ ID string }
		}
	}
	if graphql(ctx, c, g.Access, mutation, vars, &data) != nil || !data.IssueUpdate.Success || data.IssueUpdate.Issue.ID != in.Target {
		return api.Receipt{}, bridge.ErrProvider
	}
	return api.Receipt{ID: in.Target}, nil
}
