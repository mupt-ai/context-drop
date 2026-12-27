package workertransport

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type offerKey struct{}

type Offer struct{ ID, Text string }

// Offers reads pushes for the fake model. It never calls back to the server
// for them, so a test fails if the WebSocket did not actually carry the input.
func Offers(ctx context.Context) <-chan Offer {
	ch, _ := ctx.Value(offerKey{}).(chan Offer)
	return ch
}

// WorkerSession runs a fake model behind the worker's input transport.
func WorkerSession(w http.ResponseWriter, r *http.Request, secret string, model http.Handler) {
	if r.Header.Get("X-Agents-Token") != secret {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(16 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var mu sync.Mutex
	var active string
	var offers chan Offer
	for {
		var frame struct {
			ID, Type, Turn string
			Input          json.RawMessage
		}
		if wsjson.Read(ctx, conn, &frame) != nil {
			return
		}
		switch frame.Type {
		case "available":
			if wsjson.Write(ctx, conn, map[string]any{"type": "claim", "id": frame.ID}) != nil {
				return
			}
		case "run":
			var in struct{ ID string }
			if json.Unmarshal(frame.Input, &in) != nil {
				return
			}
			mu.Lock()
			if active != "" {
				mu.Unlock()
				return
			}
			active = in.ID
			offers = make(chan Offer, 128)
			input := context.WithValue(ctx, offerKey{}, offers)
			mu.Unlock()
			go func() {
				req := httptest.NewRequestWithContext(input, "POST", "/v1/turn", bytes.NewReader(frame.Input))
				req.Header.Set("X-Agents-Token", secret)
				res := httptest.NewRecorder()
				model.ServeHTTP(res, req)
				mu.Lock()
				active, offers = "", nil
				mu.Unlock()
				if wsjson.Write(ctx, conn, map[string]any{"type": "receipt", "id": in.ID, "status": res.Code, "result": json.RawMessage(res.Body.Bytes())}) != nil {
					cancel()
				}
			}()
		case "offer":
			var offer Offer
			if json.Unmarshal(frame.Input, &offer) != nil {
				return
			}
			mu.Lock()
			if active == frame.Turn && offers != nil {
				select {
				case offers <- offer:
				default:
					mu.Unlock()
					return
				}
			}
			mu.Unlock()
		}
	}
}
