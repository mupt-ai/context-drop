package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

func (r *Runtime) authenticate(ctx context.Context, req *http.Request) (id Identity, err error) {
	defer r.protect(&err)
	token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" || r.cfg.Authenticate == nil {
		return id, denied
	}
	id, err = r.cfg.Authenticate(ctx, token)
	if err != nil || id.ID == "" || id.Namespace == "" {
		return Identity{}, denied
	}
	return id, nil
}

func (r *Runtime) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.ctx.Err() != nil {
		w.WriteHeader(503)
		return
	}
	path := req.Method + " " + req.URL.Path
	switch path {
	case "GET /health":
		w.WriteHeader(204)
		return
	case "GET /ws", "GET /discover", "POST /invoke":
	default:
		http.NotFound(w, req)
		return
	}
	if !r.tryWork(0) {
		w.WriteHeader(503)
		return
	}
	held := true
	defer func() {
		if held {
			<-r.work[0]
		}
	}()
	ctx, cancel := context.WithTimeout(req.Context(), r.cfg.Limits.Timeout)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	id, err := r.authenticate(ctx, req)
	if err != nil {
		w.WriteHeader(401)
		return
	}
	if path == "GET /ws" {
		<-r.work[0]
		held = false
		r.socket(w, req, id)
		return
	}
	var q Request
	if path == "POST /invoke" {
		b, err := io.ReadAll(http.MaxBytesReader(w, req.Body, int64(r.cfg.Limits.Bytes)))
		if err != nil {
			w.WriteHeader(413)
			return
		}
		if !decode(b, &q) || q.Op != "" && q.Op != "invoke" || len(q.ID) > 128 {
			w.WriteHeader(400)
			return
		}
		q.Op = "invoke"
	} else {
		q.Op = "discover"
	}
	result, err := r.dispatch(ctx, nil, id, q)
	res := Response{Op: "result", ID: q.ID, Result: result, Error: public(err)}
	b, err := r.encode(res)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if res.Error != nil {
		switch res.Error.Code {
		case "denied":
			w.WriteHeader(403)
		case "invalid_input", "invalid_request":
			w.WriteHeader(400)
		case "busy", "unavailable":
			w.WriteHeader(503)
		case "timeout":
			w.WriteHeader(504)
		default:
			w.WriteHeader(500)
		}
	}
	_, _ = w.Write(b)
}

func (r *Runtime) encode(res Response) ([]byte, error) {
	b, err := json.Marshal(res)
	if err != nil || len(b) > r.cfg.Limits.Bytes {
		return nil, busy
	}
	return b, nil
}
