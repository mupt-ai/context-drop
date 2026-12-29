// Package cloudagents connects user accounts to remote coding sessions.
package cloudagents

import (
	"context"
	"errors"
)

type Account struct{ Token, Organization, Environment string }
type StartRequest struct{ Repo, Name, Prompt, Ref, Environment, RequestID string }
type Session struct{ ID, URL, Status, Transcript string }

// Provider manages remote sessions using a validated account.
type Provider interface {
	Validate(context.Context, Account) error
	Start(context.Context, Account, StartRequest) (Session, error)
	Read(context.Context, Account, string) (Session, error)
	Send(context.Context, Account, string, string) error
	Stop(context.Context, Account, string) error
}

var ErrUnsupported = errors.New("this operation is unavailable for this cloud provider")

// New returns nil for unknown providers. Known providers without a
// supported server API return ErrUnsupported from their operations.
func New(name string) Provider {
	switch name {
	case "claude":
		return newClaudeCloud()
	case "codex":
		return newCodexCloud()
	case "devin":
		return newDevinCloud()
	}
	return nil
}
