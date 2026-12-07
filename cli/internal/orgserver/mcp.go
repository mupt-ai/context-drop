package orgserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

// /mcp serves the org's tools (tools.go) to a personal agent (personal.go) as MCP, over HTTP: the app
// posts a JSON-RPC message and the answer comes back on the same request. There are no sessions and
// no streams, so any server sharing the database answers any call.

// mcpVersion is the protocol version spoken to an app that asks for one this server does not know.
const mcpVersion = "2025-06-18"

var mcpVersions = map[string]bool{"2024-11-05": true, "2025-03-26": true, "2025-06-18": true, "2025-11-25": true}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// toolCaller is who a request to /mcp comes from, by the token it carries; it answers the request
// itself when that is nobody. On a tailnet the connection says who is asking, so a personal agent's
// token works only from a device of the person it speaks for: a token that got out is no way in.
func (s *Server) toolCaller(w http.ResponseWriter, r *http.Request) (Caller, bool) {
	p, ok := s.store.personalFor(bearer(r))
	if ok && s.Tailnet {
		t, err := s.fromTailnet(r)
		if err != nil && !errors.Is(err, errNotTailnet) {
			unavailable(w)
			return Caller{}, false
		}
		ok = err == nil && t.user != nil && t.user.ID == p.userID
	}
	if !ok {
		// This is what sends an app to find out how to sign its person in.
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.origin(r)+`/.well-known/oauth-protected-resource"`)
		writeError(w, http.StatusUnauthorized, "unauthorized", "connect this app to context-drop first")
		return Caller{}, false
	}
	return Caller{Org: p.org, Name: p.Name, UserID: p.userID, Machine: p.machine, For: s.speaksFor(p), Access: p.Access,
		Console: s.consoleOrigin(r), IP: s.client(r)}, true
}

// handleMCP answers one JSON-RPC message, or a batch of them.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	c, ok := s.toolCaller(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", "the message is over 1 MB")
		return
	}
	var msgs []rpcMessage
	batch := bytes.HasPrefix(bytes.TrimSpace(body), []byte("["))
	if batch {
		err = json.Unmarshal(body, &msgs)
	} else {
		msgs = make([]rpcMessage, 1)
		err = json.Unmarshal(body, &msgs[0])
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, rpcMessage{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error"}})
		return
	}
	var out []rpcMessage
	for _, m := range msgs {
		if len(m.ID) == 0 || m.Method == "" { // a notification, or an answer to something never asked
			continue
		}
		res := s.mcpAnswer(w, r, c, m)
		res.JSONRPC, res.ID = "2.0", m.ID
		out = append(out, res)
	}
	switch {
	case len(out) == 0:
		w.WriteHeader(http.StatusAccepted)
	case batch:
		writeJSON(w, http.StatusOK, out)
	default:
		writeJSON(w, http.StatusOK, out[0])
	}
}

func (s *Server) mcpAnswer(w http.ResponseWriter, r *http.Request, c Caller, m rpcMessage) rpcMessage {
	switch m.Method {
	case "initialize":
		var in struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &in)
		version := in.ProtocolVersion
		if !mcpVersions[version] {
			version = mcpVersion
		}
		return rpcMessage{Result: map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "context-drop", "title": "Context Drop", "version": "1"},
			"instructions":    s.About(c),
			// The page a link opens reads these to say whose org it shows.
			"_meta": map[string]any{"org": c.Org, "for": c.For, "name": c.Name, "access": c.Access},
		}}
	case "ping":
		return rpcMessage{Result: map[string]any{}}
	case "tools/list":
		return rpcMessage{Result: map[string]any{"tools": s.Tools()}}
	case "tools/call":
		var in struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		_ = json.Unmarshal(m.Params, &in)
		// An answer may take longer than the HTTP server gives a response by default.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(s.ToolWait()))
		text, data, err := s.CallTool(r.Context(), c, in.Name, in.Arguments)
		if err != nil {
			return rpcMessage{Result: map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": err.Error()}}}}
		}
		res := map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
		if data != nil {
			res["structuredContent"] = data
		}
		return rpcMessage{Result: res}
	}
	return rpcMessage{Error: &rpcError{Code: -32601, Message: "unknown method " + m.Method}}
}
