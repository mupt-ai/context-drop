package hires

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// modelOf is the model a hire runs with: the org's own, or else the server's.
func (e *Ext) modelOf(c hire) (Model, error) {
	switch {
	case c.ModelFrom == senderPlan:
		// A read-only harness needs a model name, never a credential.
		return Model{Provider: subWorker, Model: senderPlan}, nil
	case c.ModelFrom != "" && isSub(c.Provider):
		// As the worker serves a subscription's model, whatever kind it is.
		return Model{Provider: subWorker, Model: c.Model.Model}, nil
	case untaken(c.Provider):
		// Its conversation is still read, as a model the worker opens and never calls: config refuses its messages.
		return Model{Provider: subWorker, Model: c.Model.Model}, nil
	case c.KeySealed != "" || c.ModelFrom != "":
		return c.Model, nil
	case e.Key == "":
		return Model{}, errors.New("this server has no model of its own for hires; give a key with `cdrop hire edit NAME --key`")
	}
	return e.Default, nil
}

// config is the model and key one message of a hire's runs with. On a person's subscription, the key is what
// its provider gave them, renewed where it was running out.
func (e *Ext) config(ctx context.Context, org string, c hire) (Model, string, error) {
	if c.ModelFrom == senderPlan {
		return Model{}, "", errors.New(needConsent)
	}
	if c.ModelFrom != "" && isSub(c.Provider) {
		return e.subAccess(ctx, org, c)
	}
	if untaken(c.Provider) {
		// What it kept for that provider is sent nowhere, and it is not moved to the server's model unasked.
		return Model{}, "", fmt.Errorf("it thinks with %s, which this server does not take: give it another model with `cdrop hire edit %s --key KEY`, or on its Model tab in the console", c.Provider, c.preferred())
	}
	m, err := e.modelOf(c)
	if err != nil {
		return Model{}, "", err
	}
	switch {
	case c.KeySealed != "":
		key, err := e.host.Unseal(c.KeySealed)
		return m, key, err
	case c.ModelFrom != "":
		key, err := e.savedKey(org, c)
		return m, key, err
	}
	return m, e.Key, nil
}

// ownE2B reports whether a hire's computer is on a key the org brought, its own or a saved one,
// and not on the server's account.
func (c hire) ownE2B() bool { return c.E2BSealed != "" || c.E2BFrom != "" }

// e2bKey is the key of the E2B account a hire's computer is in: its own, a saved one, or else the
// server's.
func (e *Ext) e2bKey(org string, c hire) (string, error) {
	if c.E2BSealed != "" {
		return e.host.Unseal(c.E2BSealed)
	}
	if c.E2BFrom != "" {
		return e.savedE2B(org, c)
	}
	if e.E2BKey == "" {
		return "", errors.New("this server has no E2B account for hires' computers; give a key with `cdrop hire edit NAME --e2b-key`")
	}
	return e.E2BKey, nil
}

// Model is the model a hire thinks with, and where it is served.
type Model struct {
	// Provider is anthropic, openai, google, xai, meta, openrouter, vercel-ai-gateway, dari for a Dari router (BaseURL is one of the
	// account's routers, empty for its default), a kind of subscription (see subscriptions.go), or custom for an
	// OpenAI-compatible endpoint at BaseURL.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	BaseURL  string `json:"base_url,omitempty"`
	// Credential is an explicit saved slot; empty uses the historic provider slot.
	Credential string `json:"credential,omitempty"`
}

func (m Model) slot() string { return firstOf(m.Credential, m.Provider) }

// defaultModels are the model providers an org can bring a key for, with the model used when it names
// none.
var defaultModels = map[string]string{
	"anthropic":         "claude-sonnet-5-5",
	"openai":            "gpt-6.2-sol",
	"google":            "gemini-flash-latest",
	"xai":               "grok-4.7",
	"meta":              "muse-spark-1.3",
	"openrouter":        "",
	"vercel-ai-gateway": "",
	dari:                dariRouter,
	custom:              "",
}

// dari is the provider of a Dari router: the account's default one, or one at its own endpoint. A router
// picks the model for each request, so the model it is asked for is always dariRouter.
const (
	dari       = "dari"
	dariRouter = "dari/routing"
)

// custom is the provider of an OpenAI-compatible endpoint the org or the server names by URL.
const custom = "custom"

// providerOf guesses a key's provider from how it starts.
func providerOf(key string) string {
	switch {
	case strings.HasPrefix(key, "dari_"):
		return dari
	case strings.HasPrefix(key, "sk-ant-"):
		return "anthropic"
	case strings.HasPrefix(key, "sk-or-"):
		return "openrouter"
	case strings.HasPrefix(key, "AIza"):
		return "google"
	case strings.HasPrefix(key, "xai-"):
		return "xai"
	case strings.HasPrefix(key, "sk-"):
		return "openai"
	}
	return ""
}

// complete fills in what a model leaves out, and says what is still missing. key is the key it will
// be used with.
func (m Model) complete(key string) (Model, error) {
	m, err := m.providerEndpoint(key)
	if err != nil {
		return m, err
	}
	if m.Model == "" {
		m.Model = defaultModels[m.Provider]
	}
	if m.Model == "" {
		return m, errors.New("name the model with --model")
	}
	return m, nil
}

// providerEndpoint validates the destination independently of any hire's model.
func (m Model) providerEndpoint(key string) (Model, error) {
	m.Provider, m.Model, m.BaseURL = strings.TrimSpace(m.Provider), strings.TrimSpace(m.Model), strings.TrimRight(strings.TrimSpace(m.BaseURL), "/")
	if m.Provider == "" && providerOf(key) == dari {
		// A Dari key, with a router's endpoint or for the default one.
		m.Provider = dari
	}
	if m.BaseURL != "" && m.Provider == "" {
		m.Provider = custom
	}
	if m.Provider == "" {
		m.Provider = providerOf(key)
	}
	_, ok := defaultModels[m.Provider]
	switch {
	case isSub(m.Provider):
		return m, errors.New("a subscription is signed in to, not given a key: connect it under Credentials in the console, or with `cdrop hire credentials connect`")
	case m.Provider == "":
		return m, errors.New("say whose key that is with --provider: anthropic, openai, google, xai, meta, openrouter, vercel-ai-gateway, or dari; or give an OpenAI-compatible endpoint with --base-url")
	case !ok:
		return m, errors.New("provider is anthropic, openai, google, xai, meta, openrouter, vercel-ai-gateway, or dari; or give an OpenAI-compatible endpoint with --base-url")
	case m.Provider == custom && m.BaseURL == "":
		return m, errors.New("a custom provider needs --base-url")
	case m.Provider != custom && m.Provider != dari && m.BaseURL != "":
		return m, errors.New("--base-url is for an endpoint of your own, or a Dari router's; leave out --provider with it")
	case m.Provider == dari && m.Model != "" && m.Model != dariRouter:
		return m, fmt.Errorf("a Dari router picks the model itself: leave out --model (it is asked for %s)", dariRouter)
	}
	if m.BaseURL != "" {
		if u, err := url.Parse(m.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return m, fmt.Errorf("%s is not an endpoint: give one that starts with https://", m.BaseURL)
		}
	}
	return m, nil
}
