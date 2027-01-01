// Package api provides the credential and invitation client.
package api

import (
	"contextdrop.dev/context-drop/modkit"
	"time"
)

const (
	Name                  = "auth"
	CreateKeyMethod       = Name + ".createKey"
	ListCredentialsMethod = Name + ".listCredentials"
	RevokeMethod          = Name + ".revoke"
	InviteMethod          = Name + ".invite"
	InvitationsMethod     = Name + ".invitations"
	CancelInviteMethod    = Name + ".cancelInvite"
)

type InviteInput struct {
	Email string `json:"email"`
}
type Invitation struct {
	Email     string    `json:"email"`
	ExpiresAt time.Time `json:"expires_at"`
	SignInURL string    `json:"sign_in_url"`
}

func Invite(ctx modkit.Invoker, email string) (Invitation, error) {
	return modkit.Invoke[Invitation](ctx, InviteMethod, InviteInput{Email: email})
}
func Invitations(ctx modkit.Invoker) ([]Invitation, error) {
	return modkit.Invoke[[]Invitation](ctx, InvitationsMethod, struct{}{})
}
func CancelInvite(ctx modkit.Invoker, email string) (bool, error) {
	return modkit.Invoke[bool](ctx, CancelInviteMethod, InviteInput{Email: email})
}

type Credential struct {
	ID         string    `json:"id"`
	IdentityID string    `json:"identity_id"`
	PersonID   string    `json:"person_id"`
	Owner      bool      `json:"owner"`
	Kind       string    `json:"kind"`
	Label      string    `json:"label"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}
type Issued struct {
	Token      string     `json:"token"`
	Credential Credential `json:"credential"`
}
type CreateKeyInput struct {
	Label      string `json:"label"`
	TTLSeconds int64  `json:"ttl_seconds,omitempty"`
}
type ListInput struct {
	After string `json:"after,omitempty"`
}
type RevokeInput struct {
	ID string `json:"id"`
}

func CreateKey(ctx modkit.Invoker, in CreateKeyInput) (Issued, error) {
	return modkit.Invoke[Issued](ctx, CreateKeyMethod, in)
}
func ListCredentials(ctx modkit.Invoker, in ListInput) ([]Credential, error) {
	return modkit.Invoke[[]Credential](ctx, ListCredentialsMethod, in)
}
func Revoke(ctx modkit.Invoker, id string) (bool, error) {
	return modkit.Invoke[bool](ctx, RevokeMethod, RevokeInput{ID: id})
}
