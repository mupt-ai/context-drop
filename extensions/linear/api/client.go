// Package api exposes the linear relay client.
package api

import "contextdrop.dev/context-drop/extensions/api"

const (
	Name             = "linear"
	ConnectMethod    = Name + ".connect"
	StatusMethod     = Name + ".status"
	DisconnectMethod = Name + ".disconnect"
	IncomingMethod   = Name + ".incoming"
	ReplyMethod      = Name + ".reply"
	EventsMethod     = Name + ".events"
	ReplyToMethod    = Name + ".reply_to"
	SendMethod       = Name + ".send"
	ReadMethod       = Name + ".read"
)

func Client() api.Client { return api.Client{Name: Name} }

const (
	DetailsMethod     = Name + ".details"
	SearchMethod      = Name + ".search"
	UpdateIssueMethod = Name + ".update_issue"
)

type SearchInput struct {
	Account string `json:"account"`
	Query   string `json:"query"`
	Cursor  string `json:"cursor,omitempty"`
}

func (in SearchInput) ExpectedAccount() string { return in.Account }

type Issue struct {
	ID         string `json:"id"`
	Identifier string `json:"identifier"`
	Title      string `json:"title"`
	URL        string `json:"url"`
}

type SearchResult struct {
	Issues []Issue `json:"issues"`
	Cursor string  `json:"cursor,omitempty"`
}

type UpdateIssueInput struct {
	Account     string  `json:"account"`
	Target      string  `json:"target"`
	Confirm     bool    `json:"confirm"`
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
}

func (in UpdateIssueInput) ExpectedAccount() string { return in.Account }

type Comment struct {
	ID   string `json:"id"`
	Body string `json:"body"`
}
type Details struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	URL         string    `json:"url"`
	Comments    []Comment `json:"comments"`
}
