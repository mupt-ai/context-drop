// Package api defines the common wire contract for provider extensions.
package api

import (
	"contextdrop.dev/context-drop/extensions"
	"contextdrop.dev/context-drop/modkit"
)

type Authorization struct {
	URL string `json:"url"`
}
type Status struct {
	Connected bool   `json:"connected"`
	Account   string `json:"account,omitempty"`
	By        string `json:"by,omitempty"`
}
type Message struct {
	Target string `json:"target"`
	Text   string `json:"text"`
	Thread string `json:"thread,omitempty"`
}
type Receipt struct {
	ID string `json:"id"`
}
type Target struct {
	Account string `json:"account,omitempty"`
	Target  string `json:"target"`
}
type Item struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
}

type Client struct{ Name string }

func (c Client) Connect(ctx modkit.Invoker) (Authorization, error) {
	return modkit.Invoke[Authorization](ctx, c.Name+".connect", struct{}{})
}
func (c Client) Status(ctx modkit.Invoker) (Status, error) {
	return modkit.Invoke[Status](ctx, c.Name+".status", struct{}{})
}
func (c Client) Disconnect(ctx modkit.Invoker) (Status, error) {
	return modkit.Invoke[Status](ctx, c.Name+".disconnect", struct{}{})
}
func (c Client) Send(ctx modkit.Invoker, m Message) (Receipt, error) {
	return modkit.Invoke[Receipt](ctx, c.Name+".send", m)
}
func (c Client) Read(ctx modkit.Invoker, target string) (Item, error) {
	return modkit.Invoke[Item](ctx, c.Name+".read", Target{Target: target})
}

type Cursor struct {
	After int64 `json:"after"`
}
type Envelope struct {
	ID    int64               `json:"id"`
	Event extensions.Incoming `json:"event"`
}

func (c Client) Incoming(ctx modkit.Invoker, after int64) ([]Envelope, error) {
	return modkit.Invoke[[]Envelope](ctx, c.Name+".incoming", Cursor{after})
}

// ReplyInput identifies an inbox entry in the current installation.
type ReplyInput struct {
	ID   int64  `json:"id"`
	Text string `json:"text"`
}

func (c Client) Reply(ctx modkit.Invoker, in ReplyInput) (Receipt, error) {
	return modkit.Invoke[Receipt](ctx, c.Name+".reply", in)
}

type EventsInput struct {
	Target string `json:"target"`
	After  int64  `json:"after"`
}
type ReplyToInput struct {
	Account string `json:"account,omitempty"`
	Target  string `json:"target"`
	ID      int64  `json:"id"`
	Text    string `json:"text"`
}

func (c Client) Events(ctx modkit.Invoker, in EventsInput) ([]Envelope, error) {
	return modkit.Invoke[[]Envelope](ctx, c.Name+".events", in)
}
func (c Client) ReplyTo(ctx modkit.Invoker, in ReplyToInput) (Receipt, error) {
	return modkit.Invoke[Receipt](ctx, c.Name+".reply_to", in)
}

func (in Target) ExpectedAccount() string { return in.Account }

// FeedInput with no Generation establishes a cursor at the current inbox tip.
type FeedInput struct {
	Account    string `json:"account"`
	Target     string `json:"target"`
	Kind       string `json:"kind"`
	Generation string `json:"generation,omitempty"`
	After      int64  `json:"after,omitempty"`
}
type Feed struct {
	Generation string               `json:"generation"`
	Cursor     int64                `json:"cursor"`
	Event      *extensions.Incoming `json:"event,omitempty"`
}
