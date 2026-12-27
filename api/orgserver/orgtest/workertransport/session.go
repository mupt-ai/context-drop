package workertransport

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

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
	for {
		var frame struct {
			ID, Type string
			Input    json.RawMessage
		}
		if wsjson.Read(r.Context(), conn, &frame) != nil {
			return
		}
		switch frame.Type {
		case "available":
			if wsjson.Write(r.Context(), conn, map[string]any{"type": "claim", "id": frame.ID}) != nil {
				return
			}
		case "run":
			var in struct{ ID string }
			if json.Unmarshal(frame.Input, &in) != nil {
				return
			}
			req := httptest.NewRequestWithContext(r.Context(), "POST", "/v1/turn", bytes.NewReader(frame.Input))
			req.Header.Set("X-Agents-Token", secret)
			res := httptest.NewRecorder()
			model.ServeHTTP(res, req)
			if wsjson.Write(r.Context(), conn, map[string]any{"type": "receipt", "id": in.ID, "status": res.Code, "result": json.RawMessage(res.Body.Bytes())}) != nil {
				return
			}
		}
	}
}
