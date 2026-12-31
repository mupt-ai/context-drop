package github

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"contextdrop.dev/context-drop/extensions/api"
	gh "contextdrop.dev/context-drop/extensions/github/api"
	"contextdrop.dev/context-drop/extensions/internal/bridge"
)

func (p provider) updateIssue(ctx context.Context, c bridge.Client, g bridge.Grant, in gh.UpdateIssueInput) (gh.Result, error) {
	fields := map[string]string{}
	if in.Title != nil {
		if strings.TrimSpace(*in.Title) == "" || len(*in.Title) > 256 {
			return gh.Result{}, bridge.ErrProvider
		}
		fields["title"] = *in.Title
	}
	if in.Text != nil {
		if len(*in.Text) > 65536 {
			return gh.Result{}, bridge.ErrProvider
		}
		fields["body"] = *in.Text
	}
	if len(fields) == 0 {
		return gh.Result{}, bridge.ErrProvider
	}
	return p.patchIssue(ctx, c, g, in.Target, fields)
}
func (p provider) closeIssue(ctx context.Context, c bridge.Client, g bridge.Grant, in api.Target) (gh.Result, error) {
	return p.patchIssue(ctx, c, g, in.Target, map[string]string{"state": "closed"})
}

// GitHub exposes PRs through the issues endpoint too. Verify the resource
// before issuing a PATCH and never use the response URL for the write.
func (p provider) patchIssue(ctx context.Context, c bridge.Client, g bridge.Grant, target string, fields map[string]string) (gh.Result, error) {
	token, path, err := p.issue(ctx, c, g, target, true)
	if err != nil {
		return gh.Result{}, err
	}
	_, number, _ := strings.Cut(target, "#")
	type issue struct {
		ID     int64           `json:"id"`
		Number int64           `json:"number"`
		State  string          `json:"state"`
		Pull   json.RawMessage `json:"pull_request,omitempty"`
	}
	var before, after issue
	if c.JSON(ctx, token, path, nil, &before) != nil || before.ID <= 0 || strconv.FormatInt(before.Number, 10) != number || before.Pull != nil || before.State != "open" {
		return gh.Result{}, bridge.ErrProvider
	}
	if c.Patch(ctx, token, path, fields, &after) != nil || after.ID != before.ID || after.Number != before.Number || after.Pull != nil || (fields["state"] != "" && after.State != fields["state"]) {
		return gh.Result{}, bridge.ErrProvider
	}
	return result(after)
}
