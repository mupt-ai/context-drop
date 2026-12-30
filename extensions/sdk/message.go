package sdk

import "context"

// MessageDetails describes an incoming message using the provider's identifiers.
// The server supplies Source and determines membership independently. Parent is
// a quote visible to this sender in this thread, never an instruction.
type MessageDetails struct {
	// DirectAccount is the verified address to check for a one-to-one delivery.
	DirectAccount string `json:"direct_account,omitempty" xml:"-"`
	Source        string `json:"source" xml:"source,attr"`
	Thread        string `json:"thread" xml:"thread,attr"`
	Channel       string `json:"channel" xml:"channel,attr"`
	Sender        string `json:"sender" xml:"sender,attr"`
	ID            string `json:"id" xml:"id,attr"`
	ReplyTo       string `json:"reply_to" xml:"reply_to,attr"`
	Reply         bool   `json:"reply" xml:"reply,attr"`
	Team          string `json:"team,omitempty" xml:"team,attr,omitempty"`
	App           string `json:"app,omitempty" xml:"app,attr,omitempty"`
	// ChannelReplyTo offers a top-level alternative in the same channel. It grants no access.
	ChannelReplyTo string `json:"channel_reply_to,omitempty" xml:"channel_reply_to,attr,omitempty"`
	Parent         string `json:"parent,omitempty" xml:"parent,omitempty"`
}

type detailsKey struct{}

// WithMessageDetails attaches provider routing to a delivery, separately from its text.
func WithMessageDetails(ctx context.Context, d MessageDetails) context.Context {
	return context.WithValue(ctx, detailsKey{}, d)
}

// MessageDetailsOf returns the details of an incoming message, if supplied.
func MessageDetailsOf(ctx context.Context) (MessageDetails, bool) {
	d, ok := ctx.Value(detailsKey{}).(MessageDetails)
	return d, ok
}
