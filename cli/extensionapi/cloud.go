package extensionapi

import (
	"context"
	"errors"
	"time"
)

// ErrCloudNotFound ends waits when a session disappears or is inaccessible.
var ErrCloudNotFound = errors.New("no such cloud session")

// CloudProvider is an optional in-process extension. Its extension name is
// the harness. No machine, shell arguments or provider credentials cross this API.
// ListCloud reads local tracking state only; ReadCloud fetches the live transcript.
type CloudProvider interface {
	ListCloud(context.Context, CloudScope) ([]CloudAgent, error)
	StartCloud(context.Context, CloudScope, string, string) (CloudAgent, error)
	ReadCloud(context.Context, CloudScope, string) (CloudAgent, []CloudMessage, error)
	SendCloud(context.Context, CloudScope, string, string) error
	StopCloud(context.Context, CloudScope, string, bool) error
}

// CloudScope is bound by the server, never supplied by a tool or CLI argument.
// Providers must check both fields on every operation, including listing.
type CloudScope struct{ Org, Actor string }

type CloudAgent struct {
	ID, Name, Status string
	Updated          time.Time
}

type CloudMessage struct {
	Role, Text string
	At         time.Time
}
