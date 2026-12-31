// Package extensions supplies trusted server configuration for native integrations.
package extensions

import (
	"contextdrop.dev/context-drop/modkit"
	"net/http"
)

// Incoming contains untrusted provider content. Sender is an external ID.
type Incoming struct {
	Provider, Account, Delivery, Kind, Sender, Target, Thread, Text string
}

// Config belongs to one provider on one org host. All URLs are explicit.
type Config struct {
	AuthorizeURL, TokenURL, APIURL, RedirectURL string
	ClientID, ClientSecret, WebhookSecret       string
	Key                                         []byte
	SlackReactions                              bool // opt in before authorizing additional Slack scopes
	Transport                                   http.RoundTripper
	// Deliver should be idempotent by Delivery. An error requests a retry.
	Deliver func(modkit.Context, Incoming) error
	// Dependencies and Permissions declare any relay calls needed by Deliver.
	Dependencies map[string]string
	Permissions  []string
}
