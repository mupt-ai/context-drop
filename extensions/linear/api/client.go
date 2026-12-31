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

const DetailsMethod = Name + ".details"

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
