// Package api provides typed calls to private organization mailboxes.
package api

import (
	"time"

	"contextdrop.dev/context-drop/modkit"
)

const (
	MaxRecipients      = 16
	MaxReplies         = 16
	MaxDepth           = 16
	MaxBodyBytes       = 8192
	MaxAttachments     = 4
	MaxAttachmentBytes = 512 * 1024 // Combined decoded size per message.
	MaxNameBytes       = 255
	DefaultPageSize    = 10
	MaxPageSize        = 16

	Name             = "messages"
	DownloadMethod   = Name + ".download"
	SendMethod       = Name + ".send"
	AskMethod        = Name + ".ask"
	ReplyMethod      = Name + ".reply"
	ListMethod       = Name + ".list"
	GroupBatchMethod = Name + ".group_batch"
	ReadMethod       = Name + ".read"
	InboxMethod      = Name + ".inbox"
)

type Upload struct {
	Name string `json:"name"`
	Data string `json:"data"` // Standard padded base64.
}

type Attachment struct {
	Name string `json:"name"`
	Size int    `json:"size"`
}

type DownloadInput struct {
	ID    string `json:"id"`
	Index int    `json:"index"` // Zero-based position in Message.Attachments.
}

type Message struct {
	Attachments []Attachment `json:"attachments,omitempty"`
	ID          string       `json:"id"`
	Kind        string       `json:"kind"`
	From        string       `json:"from"`
	Invoker     string       `json:"invoker"`
	To          string       `json:"to"`
	Body        string       `json:"body"`
	ParentID    string       `json:"parent_id,omitempty"`
	Depth       int          `json:"depth"`
	MaxReplies  int          `json:"max_replies"` // Enforced only when ReplyBounded is true.
	ReplyCount  int          `json:"reply_count"`
	CreatedAt   time.Time    `json:"created_at"`
	DeliveredAt *time.Time   `json:"delivered_at,omitempty"`
	ReadAt      *time.Time   `json:"read_at,omitempty"`

	ReplyBounded  bool `json:"reply_bounded"`
	HasGroupBatch bool `json:"has_group_batch,omitempty"` // Only set in outgoing list history.
}

// SavedCopy identifies an exact stored recipient copy, not a notification result.
type SavedCopy struct {
	ID string `json:"id"`
	To string `json:"to"`
}

type SendInput struct {
	Attachments []Upload `json:"attachments,omitempty"`
	To          string   `json:"to"`
	Body        string   `json:"body,omitempty"`      // Blank uses the first attachment name, if present.
	ClientID    string   `json:"client_id,omitempty"` // Optional 32 lowercase hex digits for a direct send.
}
type AskInput struct {
	To         string `json:"to"`
	Body       string `json:"body"`
	MaxReplies *int   `json:"max_replies,omitempty"`
}
type ReplyInput struct {
	ClientID    string   `json:"client_id,omitempty"` // Shares the direct send key space.
	Attachments []Upload `json:"attachments,omitempty"`
	ID          string   `json:"id"`
	Body        string   `json:"body,omitempty"` // Blank uses the first attachment name, if present.
}
type ByID struct {
	ID string `json:"id"`
}
type ListInput struct {
	After string `json:"after,omitempty"`
	Limit *int   `json:"limit,omitempty"`
}

func Download(ctx modkit.Invoker, in DownloadInput) (Upload, error) {
	return modkit.Invoke[Upload](ctx, DownloadMethod, in)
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

// GroupBatch reopens a new ordinary group send by the ID of any outgoing copy.
func GroupBatch(ctx modkit.Invoker, id string) ([]SavedCopy, error) {
	return modkit.Invoke[[]SavedCopy](ctx, GroupBatchMethod, ByID{ID: id})
}
func Read(ctx modkit.Invoker, id string) (Message, error) {
	return modkit.Invoke[Message](ctx, ReadMethod, ByID{ID: id})
}
func Inbox(ctx modkit.Invoker, in ListInput) ([]Message, error) {
	return modkit.Invoke[[]Message](ctx, InboxMethod, in)
}
