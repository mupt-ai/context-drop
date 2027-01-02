// Package server assembles the native, single-organization distribution.
package server

import (
	"context"
	"contextdrop.dev/context-drop/mods/agents"
	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/hires"
	"contextdrop.dev/context-drop/mods/hires/plans"
	"contextdrop.dev/context-drop/mods/organizations"
	"errors"
	"net"
	"net/url"
	"strings"
)

type Config struct {
	HirePlans                          *plans.Vault
	GoogleBroker                       bool
	Ask                                *agents.AskProvider
	OrganizationDomain                 string
	MembershipRoot                     string
	Provision                          func(context.Context, organizations.Job) error
	Bundles                            []Bundle
	PublicURL, DatabaseURL, OwnerEmail string
	AllowSignup, DirectoryOnly         bool
	Logins                             []*auth.Login
}

func Environment(get func(string) string) (Config, error) {
	c := Config{MembershipRoot: get("ORG_MEMBERSHIP_ROOT"), PublicURL: strings.TrimSuffix(get("SERVER_URL"), "/"), DatabaseURL: get("DATABASE_URL"), OwnerEmail: strings.TrimSpace(get("OWNER_EMAIL"))}
	var err error
	c.HirePlans, err = hires.PlanEnvironment(get)
	if err != nil {
		return Config{}, err
	}
	c.Ask, err = agents.AskEnvironment(get)
	if err != nil {
		return Config{}, err
	}
	switch get("ALLOW_SIGNUP") {
	case "true":
		c.AllowSignup = true
	case "false", "":
	default:
		return Config{}, errors.New("ALLOW_SIGNUP must be true or false")
	}
	switch get("GOOGLE_BROKER_ENABLED") {
	case "true":
		c.GoogleBroker = true
	case "", "false":
	default:
		return Config{}, errors.New("invalid GOOGLE_BROKER_ENABLED")
	}
	if broker := get("GOOGLE_BROKER_URL"); broker != "" {
		if c.GoogleBroker || get("GOOGLE_CLIENT_ID") != "" || get("GOOGLE_CLIENT_SECRET") != "" || c.AllowSignup {
			return Config{}, errors.New("broker tenants require closed signup and no Google secret")
		}
		l, err := auth.GoogleBrokerLogin(c.PublicURL, broker)
		if err != nil {
			return Config{}, err
		}
		c.Logins = append(c.Logins, l)
	}
	for _, provider := range []string{"GITHUB", "GOOGLE"} {
		id, secret := get(provider+"_CLIENT_ID"), get(provider+"_CLIENT_SECRET")
		if id == "" && secret == "" {
			continue
		}
		if id == "" || secret == "" {
			return Config{}, errors.New("incomplete " + provider + " login configuration")
		}
		if provider == "GITHUB" {
			c.Logins = append(c.Logins, auth.GitHubLogin(id, secret, "", ""))
		} else {
			c.Logins = append(c.Logins, auth.GoogleLogin(id, secret))
		}
	}
	return c, c.validate()
}

func (c Config) validate() error {
	if c.DirectoryOnly && (c.Provision == nil || !c.AllowSignup || len(c.Bundles) != 0) {
		return errors.New("directory-only mode requires provisioning, open signup and no workspace bundles")
	}
	if (c.OrganizationDomain == "") != (c.Provision == nil) {
		return errors.New("organization domain and provisioner must be configured together")
	}
	u, err := url.Parse(c.PublicURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme+"://"+u.Host != c.PublicURL ||
		(u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()))) {
		return errors.New("SERVER_URL must be an HTTPS origin or loopback HTTP origin")
	}
	if c.DatabaseURL == "" || c.OwnerEmail == "" || len(c.Logins) == 0 {
		return errors.New("set DATABASE_URL, OWNER_EMAIL and at least one login provider")
	}
	return nil
}
