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
	HistoryMethod   = Name + ".history"
	ThreadMethod    = Name + ".thread"
	ReactMethod     = Name + ".react"
	UnreactMethod   = Name + ".unreact"
	ReactionsMethod = Name + ".reactions"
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

// ThreadInput requires a root timestamp even on subsequent pages.
type ThreadInput struct {
	Account string `json:"account,omitempty"`
	Target  string `json:"target"`
	Thread  string `json:"thread"`
	Cursor  string `json:"cursor,omitempty"`
}

type MessageTarget struct {
	Account string `json:"account,omitempty"`
	Target  string `json:"target"`
	TS      string `json:"ts"`
}

type ReactionCount struct {
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
}

type Reaction struct {
	Target string `json:"target"`
	TS     string `json:"ts"`
	Emoji  string `json:"emoji"`
}

// ReactionInput optionally pins the installation without changing Reaction literals.
type ReactionInput struct {
	Account string `json:"account,omitempty"`
	Target  string `json:"target"`
	TS      string `json:"ts"`
	Emoji   string `json:"emoji"`
}

func (in HistoryInput) ExpectedAccount() string  { return in.Account }
func (in ThreadInput) ExpectedAccount() string   { return in.Account }
func (in MessageTarget) ExpectedAccount() string { return in.Account }
func (in ReactionInput) ExpectedAccount() string { return in.Account }
