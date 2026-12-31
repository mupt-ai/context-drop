// Package api exposes the slack relay client.
package api

import "contextdrop.dev/context-drop/extensions/api"

const (
	Name             = "slack"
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
	HistoryMethod = Name + ".history"
	ReactMethod   = Name + ".react"
)

type HistoryInput struct {
	Account string `json:"account,omitempty"`
	Target  string `json:"target"`
	Thread  string `json:"thread,omitempty"`
	Cursor  string `json:"cursor,omitempty"`
}
type Message struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	User   string `json:"user"`
	Thread string `json:"thread,omitempty"`
}
type History struct {
	Messages []Message `json:"messages"`
	Cursor   string    `json:"cursor,omitempty"`
}
type Reaction struct {
	Target string `json:"target"`
	TS     string `json:"ts"`
	Emoji  string `json:"emoji"`
}

func (in HistoryInput) ExpectedAccount() string { return in.Account }
