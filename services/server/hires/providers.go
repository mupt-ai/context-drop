package hires

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"contextdrop.dev/context-drop/core/hireapi"
)

// modelOf is the model a hire runs with: the org's own, or else the server's.
func (e *Ext) modelOf(c hire) (hireapi.Model, error) {
	switch {
	case c.ModelFrom == senderPlan:
		// A read-only harness needs a model name, never a credential.
		return hireapi.Model{Provider: subWorker, Model: senderPlan}, nil
	case c.ModelFrom != "" && hireapi.IsSub(c.Provider):
		// As the worker serves a subscription's model, whatever kind it is.
		return hireapi.Model{Provider: subWorker, Model: c.Model.Model}, nil
	case untaken(c.Provider):
		// Its conversation is still read, as a model the worker opens and never calls: config refuses its messages.
		return hireapi.Model{Provider: subWorker, Model: c.Model.Model}, nil
	case c.KeySealed != "" || c.ModelFrom != "":
		return c.Model, nil
	case e.Key == "":
		return hireapi.Model{}, errors.New("this server has no model of its own for hires; give a key with `cdrop hire edit NAME --key`")
	}
	return e.Default, nil
}

// config is the model and key one message of a hire's runs with. On a person's subscription, the key is what
// its provider gave them, renewed where it was running out.
func (e *Ext) config(ctx context.Context, org string, c hire) (hireapi.Model, string, error) {
	if c.ModelFrom == senderPlan {
		return hireapi.Model{}, "", errors.New(needConsent)
	}
	if c.ModelFrom != "" && hireapi.IsSub(c.Provider) {
		return e.subAccess(ctx, org, c)
	}
	if untaken(c.Provider) {
		// What it kept for that provider is sent nowhere, and it is not moved to the server's model unasked.
		return hireapi.Model{}, "", fmt.Errorf("it thinks with %s, which this server does not take: give it another model with `cdrop hire edit %s --key KEY`, or on its Model tab in the console", c.Provider, c.preferred())
	}
	m, err := e.modelOf(c)
	if err != nil {
		return hireapi.Model{}, "", err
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

// providerOf guesses a key's provider from how it starts.
func providerOf(key string) string {
	switch {
	case strings.HasPrefix(key, "dari_"):
		return hireapi.Dari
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
func complete(m hireapi.Model, key string) (hireapi.Model, error) {
	m, err := providerEndpoint(m, key)
	if err != nil {
		return m, err
	}
	if m.Model == "" {
		m.Model = hireapi.DefaultModels[m.Provider]
	}
	if m.Model == "" {
		return m, errors.New("name the model with --model")
	}
	return m, nil
}

// providerEndpoint validates the destination independently of any hire's model.
func providerEndpoint(m hireapi.Model, key string) (hireapi.Model, error) {
	m.Provider, m.Model, m.BaseURL = strings.TrimSpace(m.Provider), strings.TrimSpace(m.Model), strings.TrimRight(strings.TrimSpace(m.BaseURL), "/")
	if m.Provider == "" && providerOf(key) == hireapi.Dari {
		// A Dari key, with a router's endpoint or for the default one.
		m.Provider = hireapi.Dari
	}
	if m.BaseURL != "" && m.Provider == "" {
		m.Provider = hireapi.Custom
	}
	if m.Provider == "" {
		m.Provider = providerOf(key)
	}
	_, ok := hireapi.DefaultModels[m.Provider]
	switch {
	case hireapi.IsSub(m.Provider):
		return m, errors.New("a subscription is signed in to, not given a key: connect it under Credentials in the console, or with `cdrop hire credentials connect`")
	case m.Provider == "":
		return m, errors.New("say whose key that is with --provider: anthropic, openai, google, xai, meta, openrouter, vercel-ai-gateway, or dari; or give an OpenAI-compatible endpoint with --base-url")
	case !ok:
		return m, errors.New("provider is anthropic, openai, google, xai, meta, openrouter, vercel-ai-gateway, or dari; or give an OpenAI-compatible endpoint with --base-url")
	case m.Provider == hireapi.Custom && m.BaseURL == "":
		return m, errors.New("a custom provider needs --base-url")
	case m.Provider != hireapi.Custom && m.Provider != hireapi.Dari && m.BaseURL != "":
		return m, errors.New("--base-url is for an endpoint of your own, or a Dari router's; leave out --provider with it")
	case m.Provider == hireapi.Dari && m.Model != "" && m.Model != hireapi.DariRouter:
		return m, fmt.Errorf("a Dari router picks the model itself: leave out --model (it is asked for %s)", hireapi.DariRouter)
	}
	if m.BaseURL != "" {
		if u, err := url.Parse(m.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return m, fmt.Errorf("%s is not an endpoint: give one that starts with https://", m.BaseURL)
		}
	}
	return m, nil
}
