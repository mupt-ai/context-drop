// Package api exposes the linear relay client.
package api

import "contextdrop.dev/context-drop/extensions/api"

const (
	Name             = "linear"
	ConnectMethod    = Name + ".connect"
	StatusMethod     = Name + ".status"
	DisconnectMethod = Name + ".disconnect"
	SendMethod       = Name + ".send"
	ReadMethod       = Name + ".read"
)

func Client() api.Client { return api.Client{Name: Name} }
