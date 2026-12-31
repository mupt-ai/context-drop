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
	SendMethod       = Name + ".send"
	ReadMethod       = Name + ".read"
)

func Client() api.Client { return api.Client{Name: Name} }
