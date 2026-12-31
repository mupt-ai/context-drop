package client

import (
	"context"
	"errors"
	"time"

	"contextdrop.dev/context-drop/core"
	"github.com/coder/websocket/wsjson"
)

// WatchMailbox subscribes with the agent's own token. It signals wake once
// after subscription (to catch up offline mail) and on messages.available.
// Use a buffered channel of size one and drain the durable inbox on each wake.
// On disconnect the caller can resubscribe. Keep polling as a fallback since
// notifications are best effort.
func WatchMailbox(ctx context.Context, origin, token string, wake chan<- struct{}) error {
	if cap(wake) == 0 || token == "" {
		return errors.New("expected agent token and buffered mailbox channel")
	}
	server, err := Server(origin)
	if err != nil {
		return err
	}
	handshake, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ws, err := dialRelay(handshake, server, token)
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	sub := core.Request{Op: "subscribe", ID: "mailbox", Name: "messages.available"}
	if err := wsjson.Write(handshake, ws, sub); err != nil {
		return err
	}
	// An event can race the acknowledgement. The initial wake covers it.
	for {
		var ack core.Response
		if err := wsjson.Read(handshake, ws, &ack); err != nil {
			return err
		}
		if ack.Op == "event" {
			continue
		}
		if ack.Op != "result" || ack.ID != sub.ID {
			return errors.New("unexpected mailbox subscription response")
		}
		if ack.Error != nil {
			return ack.Error
		}
		break
	}
	cancel()
	signal := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	signal()
	for {
		var event core.Response
		if err := wsjson.Read(ctx, ws, &event); err != nil {
			return err
		}
		if event.Op == "event" && event.Name == sub.Name {
			signal()
		}
	}
}
