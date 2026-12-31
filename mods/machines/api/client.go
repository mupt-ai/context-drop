// Package api provides the typed machines client.
package api

import "contextdrop.dev/context-drop/modkit"

const (
	Name            = "machines"
	RegisterMethod  = Name + ".register"
	HeartbeatMethod = Name + ".heartbeat"
	GetMethod       = Name + ".get"
	ListMethod      = Name + ".list"
	RenameMethod    = Name + ".rename"
	RevokeMethod    = Name + ".revoke"
)

func Register(ctx modkit.Invoker, in RegisterInput) (Machine, error) {
	return modkit.Invoke[Machine](ctx, RegisterMethod, in)
}

func Heartbeat(ctx modkit.Invoker) (Machine, error) {
	return modkit.Invoke[Machine](ctx, HeartbeatMethod, HeartbeatInput{})
}

func Get(ctx modkit.Invoker, id string) (Machine, error) {
	return modkit.Invoke[Machine](ctx, GetMethod, ByID{ID: id})
}

func List(ctx modkit.Invoker, in ListInput) ([]Machine, error) {
	return modkit.Invoke[[]Machine](ctx, ListMethod, in)
}

func Rename(ctx modkit.Invoker, in RenameInput) (Machine, error) {
	return modkit.Invoke[Machine](ctx, RenameMethod, in)
}

func Revoke(ctx modkit.Invoker, id string) (Machine, error) {
	return modkit.Invoke[Machine](ctx, RevokeMethod, ByID{ID: id})
}

// ActiveOwner resolves the owner for a nested call from the owner or device.
// A machine can accept queued work while offline, but never after revocation.
func ActiveOwner(ctx modkit.Context, id string) (string, error) {
	m, err := Get(ctx, id)
	if err != nil {
		return "", err
	}
	if m.RevokedAt != nil {
		return "", &modkit.Error{Code: "not_found", Message: "machine not found"}
	}
	return m.OwnerID, nil
}
