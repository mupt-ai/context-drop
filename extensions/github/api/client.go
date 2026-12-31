// Package api exposes the github relay client.
package api

import "contextdrop.dev/context-drop/extensions/api"

const (
	Name             = "github"
	ConnectMethod    = Name + ".connect"
	StatusMethod     = Name + ".status"
	DisconnectMethod = Name + ".disconnect"
	SendMethod       = Name + ".send"
	ReadMethod       = Name + ".read"
)

func Client() api.Client { return api.Client{Name: Name} }
