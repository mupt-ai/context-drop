package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"contextdrop.dev/context-drop/core"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Event includes the publication's server-supplied caller and path.
type Event struct {
	Name   string
	Input  json.RawMessage
	Access core.Access
}

// Subscription owns one socket. Close it when finished.
type Subscription struct {
	conn   *websocket.Conn
	events chan Event
	err    error // read after events closes
}

// Next waits for one event. Canceling this wait leaves the subscription open.
func (s *Subscription) Next(ctx context.Context) (Event, error) {
	select {
	case <-ctx.Done():
		return Event{}, ctx.Err()
	case e, ok := <-s.events:
		if !ok {
			return Event{}, s.err
		}
		return e, nil
	}
}

// Close unsubscribes by disconnecting the socket.
func (s *Subscription) Close() error { return s.conn.CloseNow() }

// Subscribe waits for the relay acknowledgment. ctx controls setup only.
// A slow consumer that fills the queue is disconnected with an explicit error.
func (c *Client) Subscribe(ctx context.Context, name string) (*Subscription, error) {
	s, err := c.open(ctx, core.Request{Op: "subscribe", ID: "1", Name: name})
	if err != nil {
		return nil, err
	}
	go func() {
		defer close(s.events)
		defer s.Close()
		for {
			var frame core.Response
			if err := wsjson.Read(context.Background(), s.conn, &frame); err != nil {
				s.err = err
				return
			}
			if err := s.enqueue(name, frame); err != nil {
				s.err = err
				return
			}
		}
	}()
	return s, nil
}

func (s *Subscription) enqueue(name string, f core.Response) error {
	if f.Op != "event" || f.Name != name || f.Access == nil || f.Access.Name != name || f.Access.Action != "publish" || len(f.Input) == 0 {
		return errors.New("sdk: invalid event")
	}
	select {
	case s.events <- Event{name, f.Input, *f.Access}:
		return nil
	default:
		return errors.New("sdk: event queue full")
	}
}

// Publish sends one event over a short-lived WebSocket and waits for acknowledgment.
func (c *Client) Publish(ctx context.Context, name string, input any) error {
	b, err := json.Marshal(input)
	if err != nil {
		return err
	}
	s, err := c.open(ctx, core.Request{Op: "publish", ID: "1", Name: name, Input: b})
	if err != nil {
		return err
	}
	s.Close()
	return nil
}

func (c *Client) open(ctx context.Context, q core.Request) (*Subscription, error) {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	conn, err := c.dialRelay(ctx)
	if err != nil {
		return nil, err
	}
	s := &Subscription{conn: conn, events: make(chan Event, 64)}
	if err = s.start(ctx, q); err != nil {
		conn.CloseNow()
		return nil, err
	}
	return s, nil
}

func (c *Client) dialRelay(ctx context.Context) (*websocket.Conn, error) {
	conn, _, err := websocket.Dial(ctx, c.base.JoinPath("ws").String(), &websocket.DialOptions{HTTPClient: transport, HTTPHeader: map[string][]string{"Authorization": {"Bearer " + c.token}}})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(maxResponse)
	var hello core.Response
	if err := wsjson.Read(ctx, conn, &hello); err != nil {
		conn.CloseNow()
		return nil, err
	}
	if hello.Op != "connected" || hello.ID == "" {
		conn.CloseNow()
		return nil, errors.New("sdk: invalid relay greeting")
	}
	return conn, nil
}

func (s *Subscription) start(ctx context.Context, q core.Request) error {
	if err := wsjson.Write(ctx, s.conn, q); err != nil {
		return err
	}
	for {
		var f core.Response
		if err := wsjson.Read(ctx, s.conn, &f); err != nil {
			return err
		}
		// A concurrent publisher can reach the socket before the subscribe reply.
		if f.Op == "event" && q.Op == "subscribe" {
			if err := s.enqueue(q.Name, f); err != nil {
				return err
			}
			continue
		}
		if f.Op != "result" || f.ID != q.ID {
			return errors.New("sdk: invalid acknowledgment")
		}
		if f.Error != nil {
			return f.Error
		}
		return nil
	}
}
