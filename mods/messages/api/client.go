// Package api provides typed calls to private organization mailboxes.
package api

import (
	"time"

	"contextdrop.dev/context-drop/modkit"
)

const (
	MaxRecipients   = 16
	MaxReplies      = 16
	MaxDepth        = 16
	MaxBodyBytes    = 8192
	DefaultPageSize = 10
	MaxPageSize     = 16

	Name        = "messages"
	SendMethod  = Name + ".send"
	AskMethod   = Name + ".ask"
	ReplyMethod = Name + ".reply"
	ListMethod  = Name + ".list"
	ReadMethod  = Name + ".read"
	InboxMethod = Name + ".inbox"
)

type Message struct {
	ID          string     `json:"id"`
	Kind        string     `json:"kind"`
	From        string     `json:"from"`
	Invoker     string     `json:"invoker"`
	To          string     `json:"to"`
	Body        string     `json:"body"`
	ParentID    string     `json:"parent_id,omitempty"`
	Depth       int        `json:"depth"`
	MaxReplies  int        `json:"max_replies"`
	ReplyCount  int        `json:"reply_count"`
	CreatedAt   time.Time  `json:"created_at"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
	ReadAt      *time.Time `json:"read_at,omitempty"`
}

type SendInput struct {
	To   string `json:"to"`
	Body string `json:"body"`
}
type AskInput struct {
	To         string `json:"to"`
	Body       string `json:"body"`
	MaxReplies *int   `json:"max_replies,omitempty"`
}
type ReplyInput struct {
	ID   string `json:"id"`
	Body string `json:"body"`
}
type ByID struct {
	ID string `json:"id"`
}
type ListInput struct {
	After string `json:"after,omitempty"`
	Limit *int   `json:"limit,omitempty"`
}

func Send(ctx modkit.Invoker, in SendInput) ([]Message, error) {
	return modkit.Invoke[[]Message](ctx, SendMethod, in)
}
func Ask(ctx modkit.Invoker, in AskInput) ([]Message, error) {
	return modkit.Invoke[[]Message](ctx, AskMethod, in)
}
func Reply(ctx modkit.Invoker, in ReplyInput) (Message, error) {
	return modkit.Invoke[Message](ctx, ReplyMethod, in)
}
func List(ctx modkit.Invoker, in ListInput) ([]Message, error) {
	return modkit.Invoke[[]Message](ctx, ListMethod, in)
}
func Read(ctx modkit.Invoker, id string) (Message, error) {
	return modkit.Invoke[Message](ctx, ReadMethod, ByID{ID: id})
}
func Inbox(ctx modkit.Invoker, in ListInput) ([]Message, error) {
	return modkit.Invoke[[]Message](ctx, InboxMethod, in)
}
