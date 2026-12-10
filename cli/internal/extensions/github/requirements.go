package github

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

type checkSource struct {
	name string
	app  int64
}

type commitStatus struct {
	ID             int64
	Context, State string
	Creator        struct{ Login, Type string }
}

// GitHub returns newest first. Preserve distinct contexts even when a check run
// has the same name; a green check must never hide a failing legacy status.
func (c apiClient) latestStatuses(ctx context.Context, root, sha string) (map[string]commitStatus, error) {
	latest := map[string]commitStatus{}
	seen := map[int64]bool{}
	for page := 1; ; page++ {
		var batch []commitStatus
		if err := c.get(ctx, fmt.Sprintf("%s/commits/%s/statuses?per_page=100&page=%d", root, sha, page), &batch); err != nil {
			return nil, fmt.Errorf("commit statuses unavailable: %w", err)
		}
		if batch == nil {
			return nil, errors.New("missing commit status data")
		}
		for _, s := range batch {
			if s.ID <= 0 || s.Context == "" || seen[s.ID] {
				return nil, errors.New("commit status data is incomplete or changed")
			}
			seen[s.ID] = true
			name := strings.ToLower(s.Context)
			if _, ok := latest[name]; ok {
				continue
			}
			if s.State != "success" {
				return nil, fmt.Errorf("commit status %q is %q", s.Context, s.State)
			}
			latest[name] = s
		}
		if len(batch) < 100 {
			return latest, nil
		}
	}
}

type requiredCheck struct {
	Context string
	AppID   int64 `json:"app_id"`
}

func (c apiClient) requiredChecks(ctx context.Context, root, branch string) ([]requiredCheck, error) {
	path := url.PathEscape(branch)
	var base struct {
		Name       string
		Protected  *bool
		Protection *struct {
			Required *struct {
				Enforcement string `json:"enforcement_level"`
				Checks      []requiredCheck
				Contexts    []string
			} `json:"required_status_checks"`
		}
	}
	if err := c.get(ctx, root+"/branches/"+path, &base); err != nil {
		return nil, err
	}
	if base.Name != branch || base.Protected == nil {
		return nil, errors.New("base branch protection unavailable")
	}
	if *base.Protected && base.Protection == nil {
		return nil, errors.New("base branch protection unavailable")
	}
	// A protected branch can have only rulesets or PR review requirements.
	// Classic protection may expose contexts, app-bound checks, or both.
	var checks []requiredCheck
	if base.Protection != nil {
		if classic := base.Protection.Required; classic != nil && classic.Enforcement != "off" {
			if classic.Checks == nil && classic.Contexts == nil {
				return nil, errors.New("required base branch checks unavailable")
			}
			checks = append(checks, classic.Checks...)
			for _, name := range classic.Contexts {
				checks = append(checks, requiredCheck{Context: name})
			}
		}
	}
	for page := 1; ; page++ {
		var rules []struct {
			Type       string
			Parameters struct {
				Required []struct {
					Context       string
					IntegrationID int64 `json:"integration_id"`
				} `json:"required_status_checks"`
			}
		}
		if err := c.get(ctx, fmt.Sprintf("%s/rules/branches/%s?per_page=100&page=%d", root, path, page), &rules); err != nil {
			return nil, fmt.Errorf("base branch rules unavailable: %w", err)
		}
		if rules == nil {
			return nil, errors.New("missing base branch rules")
		}
		for _, r := range rules {
			switch r.Type {
			case "":
				return nil, errors.New("incomplete base branch rules")
			case "workflows":
				return nil, errors.New("cannot verify a ruleset-required workflow on the PR head")
			case "required_status_checks":
				if r.Parameters.Required == nil {
					return nil, errors.New("missing required status check definitions")
				}
				for _, s := range r.Parameters.Required {
					checks = append(checks, requiredCheck{Context: s.Context, AppID: s.IntegrationID})
				}
			}
		}
		if len(rules) < 100 {
			return checks, nil
		}
	}
}

// The combined status response omits the creator. For app-bound legacy statuses
// verify the GitHub Bot account that actually posted the status and its app ID.
func (c apiClient) matchRequirements(ctx context.Context, required []requiredCheck, runs map[checkSource]bool, statuses map[string]commitStatus) error {
	apps := map[string]int64{}
	for _, r := range required {
		if r.Context == "" || r.AppID < -1 {
			return errors.New("invalid required check definition")
		}
		id := max(r.AppID, 0)
		if runs[checkSource{r.Context, id}] {
			continue
		}
		s, ok := statuses[strings.ToLower(r.Context)]
		if ok {
			if id == 0 {
				continue
			}
			slug, bot := strings.CutSuffix(s.Creator.Login, "[bot]")
			if bot && s.Creator.Type == "Bot" && slug != "" && !strings.ContainsAny(slug, "/\\.%") {
				verified, known := apps[slug]
				if !known {
					var app struct {
						ID   int64
						Slug string
					}
					if err := c.get(ctx, "/apps/"+url.PathEscape(slug), &app); err != nil {
						return fmt.Errorf("required status app unavailable: %w", err)
					}
					if app.Slug != slug || app.ID <= 0 {
						return errors.New("could not verify status app")
					}
					verified = app.ID
					apps[slug] = verified
				}
				if verified == id {
					continue
				}
			}
		}
		return fmt.Errorf("required check %q from the expected source is missing on the PR head", r.Context)
	}
	return nil
}
