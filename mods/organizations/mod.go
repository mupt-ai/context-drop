// Package organizations queues isolated organization deployments on a signup host.
package organizations

import (
	"context"
	"errors"
	"net/mail"
	"regexp"
	"strings"

	"contextdrop.dev/context-drop/modkit"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

const Name = "organizations"

type Config struct {
	DomainSuffix string
	// VerifiedEmail must resolve the current caller from a trusted account
	// binding. A user-editable profile or request parameter is not evidence.
	VerifiedEmail func(modkit.Context) (string, error)
}

type Organization struct {
	Slug   string `json:"slug"`
	URL    string `json:"url"`
	Status string `json:"status"`
}

type Create struct {
	Slug string `json:"slug"`
}

func Mod(cfg Config) modkit.Definition {
	return modkit.Definition{
		Name: Name, Version: "1.0.0", Description: "Create and track your organizations",
		Requires: map[string]string{storage.Name: "1.1.0"}, Permissions: []string{storage.QueryMethod},
		Start: func(context.Context) error {
			if cfg.VerifiedEmail == nil || len(cfg.DomainSuffix) > 220 || !domain(cfg.DomainSuffix) {
				return errors.New("organizations: verified identity and a DNS suffix required")
			}
			return nil
		},
		Methods: map[string]modkit.Method{
			"create": modkit.Handle("Queue an organization or return your existing reservation", cfg.create),
			"list":   modkit.Handle("List your organizations", cfg.list),
		},
	}
}

var (
	person = regexp.MustCompile(`^person:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	slug   = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}[a-z0-9]$`)
	label  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	denied = &modkit.Error{Code: "denied", Message: "verified account required"}
)

func domain(s string) bool {
	labels := strings.Split(s, ".")
	for _, part := range labels {
		if !label.MatchString(part) {
			return false
		}
	}
	last := labels[len(labels)-1]
	return len(labels) > 1 && len(last) >= 2 && last[0] >= 'a'
}

func (cfg Config) owner(ctx modkit.Context) (string, error) {
	c := ctx.Caller()
	if c.Provider || c != ctx.Invoker() || !person.MatchString(c.ID) || cfg.VerifiedEmail == nil {
		return "", denied
	}
	email, err := cfg.VerifiedEmail(ctx)
	if err != nil || len(email) > 254 {
		return "", denied
	}
	address, err := mail.ParseAddress(email)
	local, host, ok := strings.Cut(email, "@")
	if err != nil || address.Address != email || !ok || len(local) > 64 || !domain(strings.ToLower(host)) {
		return "", denied
	}
	return email, nil
}

func (cfg Config) create(ctx modkit.Context, in Create) (Organization, error) {
	email, err := cfg.owner(ctx)
	if err != nil {
		return Organization{}, err
	}
	switch in.Slug {
	case "admin", "api", "app", "auth", "console", "dashboard", "docs", "help", "login", "mail", "root", "signup", "static", "status", "support", "www":
		return Organization{}, &modkit.Error{Code: "invalid_input", Message: "reserved slug"}
	}
	if !slug.MatchString(in.Slug) || strings.Contains(in.Slug, "--") {
		return Organization{}, &modkit.Error{Code: "invalid_input", Message: "expected 3-32 lowercase letters, digits or single hyphens; start with a letter and end with a letter or digit"}
	}
	rows, err := storage.Query[Organization](ctx, "create", map[string]string{
		"owner": ctx.Caller().ID, "email": email, "slug": in.Slug, "url": "https://" + in.Slug + "." + cfg.DomainSuffix,
	})
	if err != nil {
		return Organization{}, err
	}
	if len(rows) != 1 {
		return Organization{}, &modkit.Error{Code: "conflict", Message: "organization unavailable or limit reached"}
	}
	return rows[0], nil
}

func (cfg Config) list(ctx modkit.Context, _ struct{}) ([]Organization, error) {
	if _, err := cfg.owner(ctx); err != nil {
		return nil, err
	}
	rows, err := storage.Query[Organization](ctx, "list", map[string]string{"owner": ctx.Caller().ID})
	if rows == nil && err == nil {
		rows = []Organization{}
	}
	return rows, err
}
