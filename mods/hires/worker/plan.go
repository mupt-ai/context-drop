package worker

import (
	"context"
	"errors"
	"strings"

	"contextdrop.dev/context-drop/modkit"
)

// Message is one plain-text message in a model conversation.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Plan completes conversations using the claimed hire's personal subscription.
// The runner receives neither provider credentials nor control over the hire,
// model selection or lease. RunOne serializes requests on its relay invoker.
type Plan struct {
	requests chan planRequest
	done     <-chan struct{}
}

type planRequest struct {
	messages []Message
	reply    chan planResponse
}

type planResponse struct {
	text string
	err  error
}

// Complete asks the relay to complete this turn's conversation. It never uses
// an external model endpoint, including when the plan is unavailable.
func (p *Plan) Complete(ctx context.Context, messages []Message) (string, error) {
	if p == nil {
		return "", errors.New("no plan completion available")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	r := planRequest{messages: append([]Message(nil), messages...), reply: make(chan planResponse, 1)}
	select {
	case <-p.done:
		return "", context.Canceled
	case <-ctx.Done():
		return "", ctx.Err()
	case p.requests <- r:
	}
	select {
	case <-p.done:
		return "", context.Canceled
	case <-ctx.Done():
		return "", ctx.Err()
	case out := <-r.reply:
		return out.text, out.err
	}
}

func completePlan(client modkit.Invoker, id, lease string, messages []Message) (string, error) {
	out, err := modkit.Invoke[struct {
		Text string `json:"text"`
	}](client, "hires.planComplete", struct {
		ID       string    `json:"id"`
		Lease    string    `json:"lease"`
		Messages []Message `json:"messages"`
	}{id, lease, messages})
	if err != nil {
		// Provider diagnostics must not escape into worker errors or logs.
		return "", errors.New("plan completion failed")
	}
	if len(out.Text) > 98304 || strings.TrimSpace(out.Text) == "" {
		return "", errors.New("invalid plan response")
	}
	return out.Text, nil
}
