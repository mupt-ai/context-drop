package workertest

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type Offer struct {
	ID, Text string
	By       By
}

// By is whose message it is, as the server tells the worker.
type By struct {
	Person string `json:"person,omitempty"`
	Since  string `json:"since,omitempty"`
	Sender string `json:"sender,omitempty"`
	To     string `json:"to,omitempty"`
	For    *struct {
		Person string `json:"person,omitempty"`
		Since  string `json:"since,omitempty"`
	} `json:"for,omitempty"`
}

// WorkerSession delivers real socket frames directly to the test model.
func WorkerSession[T any](w http.ResponseWriter, r *http.Request, secret string, model func(context.Context, T, <-chan Offer) (int, any)) {
	if r.Header.Get("X-Agents-Token") != secret {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(20 << 20)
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
		switch {
		case frame.Type == "input" && frame.Turn == "":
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
			var input T
			if json.Unmarshal(frame.Input, &input) != nil {
				mu.Unlock()
				return
			}
			queue := offers
			mu.Unlock()
			go func() {
				code, result := model(ctx, input, queue)
				mu.Lock()
				active, offers = "", nil
				mu.Unlock()
				if wsjson.Write(ctx, conn, map[string]any{"type": "receipt", "id": in.ID, "status": code, "result": result}) != nil {
					cancel()
				}
			}()
		case frame.Type == "input":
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
