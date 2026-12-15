package billing

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/billing/internal/identity"
)

var errMissing = errors.New("missing operation")

const prepaidURL = "https://routing.dari.dev/v1/prepaid"
const prepaidModel = "gpt-6-luna"
const holdMicros = 265572
const maxBody = 524288

func (i *Inference) gateway(ctx context.Context, path string, body []byte, out any) error {
	method := "GET"
	if body != nil {
		method = "POST"
	}
	req, err := http.NewRequestWithContext(ctx, method, prepaidURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+i.gatewayKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := i.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return errMissing
	}
	if resp.StatusCode != 200 {
		return errInference
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return errInference
	}
	return json.Unmarshal(raw, out)
}

func (i *Inference) Ready(ctx context.Context) bool {
	var caps struct {
		Model  string
		Tokens int `json:"max_output_tokens"`
		Bytes  int `json:"max_body_bytes"`
		Limit  int `json:"required_microusd"`
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return i.gateway(ctx, "", nil, &caps) == nil && caps.Model == prepaidModel && caps.Tokens == 4096 && caps.Bytes == maxBody && caps.Limit == holdMicros
}

type receipt struct {
	ID, Status string
	Cost       *int64 `json:"cost_microusd"`
	Completion json.RawMessage
}

func (i *Inference) record(ctx context.Context, org identity.Org, id string, r receipt) error {
	if r.ID != id || r.Cost == nil || !(r.Status == "settled" && *r.Cost > 0 || (r.Status == "rejected" || r.Status == "waived") && *r.Cost == 0) {
		return errInference
	}
	return i.settle(ctx, org, id, r.Cost)
}

// Never repeat a POST. Poll the oldest holds first, including those left by
// a disconnected worker or a crash before the original response was stored.
func (i *Inference) reconcile(ctx context.Context) error {
	// No report is not evidence of usage. Once the worker grant and the
	// sandbox expiry have both passed, the platform absorbs unknown cost.
	var org, id, kind string
	var opened int64
	err := i.db.QueryRowContext(ctx, `UPDATE inference_calls SET checked=? WHERE operation=(SELECT operation FROM inference_calls WHERE (kind='inference' OR opened<?) AND cost IS NULL AND checked<? ORDER BY checked,operation LIMIT 1) RETURNING org,operation,kind,opened`, time.Now().Unix(), time.Now().Unix()-7200, time.Now().Unix()-60).Scan(&org, &id, &kind, &opened)
	if err != nil {
		return err
	}
	o, err := identity.ParseKey(org)
	if err != nil {
		return err
	}
	if kind == "computer" {
		zero := int64(0)
		return i.settle(ctx, o, id, &zero)
	}
	var r receipt
	err = i.gateway(ctx, "/"+id, nil, &r)
	// A 404 is never proof of non-use. A terminal cancellation freezes
	// the UUID upstream, including when a delayed dispatch races us.
	if errors.Is(err, errMissing) && time.Now().Unix()-opened >= 600 {
		err = i.gateway(ctx, "/"+id+"/cancel", []byte(`{}`), &r)
	}
	if err != nil {
		return err
	}
	return i.record(ctx, o, id, r)
}

func (i *Inference) Run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := i.reconcile(ctx); err != nil && !errors.Is(err, sql.ErrNoRows) {
				slog.Warn("prepaid hold remains unresolved")
			}
		}
	}
}

type grant struct {
	Org, Hire, Job, Hold string
	Expires              int64
}

func (i *Inference) authorize(ctx context.Context, header string) (grant, identity.Org, error) {
	var g grant
	payload, sig, ok := strings.Cut(strings.TrimPrefix(header, "Bearer "), ".")
	mac := hmac.New(sha256.New, []byte(i.signingKey))
	mac.Write([]byte("inference-v1:" + payload))
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if !ok || err != nil || !hmac.Equal([]byte(sig), []byte(base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))) || json.Unmarshal(raw, &g) != nil || len(g.Hold) != 41 || g.Hold[0] != 'm' || g.Hire == "" || g.Job == "" || time.Now().Unix() >= g.Expires || g.Expires > time.Now().Unix()+1860 {
		return g, identity.Org{}, errInference
	}
	org, err := identity.ParseKey(g.Org)
	if err != nil {
		return g, org, err
	}
	if exists, err := i.orgs.Exists(ctx, org); err != nil || !exists {
		return g, org, errInference
	}
	return g, org, nil
}

// Only text and function tools cross this boundary. pi-ai also encodes text as
// an array of parts. Reject other inputs rather than silently dropping images.
func prepaidBody(raw []byte) ([]byte, error) {
	var in struct {
		Model    string
		Messages []map[string]any
		Tools    json.RawMessage
		Choice   string `json:"tool_choice"`
	}
	if json.Unmarshal(raw, &in) != nil || in.Model != prepaidModel || len(in.Messages) == 0 {
		return nil, errInference
	}
	for _, m := range in.Messages {
		if parts, ok := m["content"].([]any); ok {
			var text []string
			for _, part := range parts {
				p, _ := part.(map[string]any)
				s, ok := p["text"].(string)
				if !ok || p["type"] != "text" {
					return nil, errInference
				}
				text = append(text, s)
			}
			m["content"] = strings.Join(text, "\n")
		}
		delete(m, "reasoning_content")
		if m["role"] == "tool" {
			delete(m, "name")
		}
	}
	out := map[string]any{"messages": in.Messages, "max_cost_microusd": holdMicros, "max_output_tokens": 4096}
	if len(in.Tools) > 0 && string(in.Tools) != "[]" && string(in.Tools) != "null" {
		out["tools"] = in.Tools
	}
	if in.Choice != "" && out["tools"] != nil {
		out["tool_choice"] = in.Choice
	}
	b, err := json.Marshal(out)
	if err != nil || len(b) > maxBody {
		return nil, errInference
	}
	return b, nil
}

// Renewed grants, SDK retries and worker restarts for the same logical call
// all contend for one operation. The database winner alone may dispatch.
func operation(g grant, body []byte) string {
	scope, _ := json.Marshal([]string{g.Org, g.Hire, g.Job})
	sum := sha256.Sum256(append(scope, body...))
	sum[6] = sum[6]&15 | 64
	sum[8] = sum[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func (i *Inference) Chat(w http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	g, org, err := i.authorize(ctx, req.Header.Get("Authorization"))
	if err != nil {
		http.Error(w, "invalid hire grant", 403)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxBody))
	if err != nil {
		http.Error(w, "request too large", 413)
		return
	}
	body, err := prepaidBody(raw)
	if err != nil {
		http.Error(w, "unsupported inference request", 400)
		return
	}
	if !i.Ready(ctx) {
		http.Error(w, "prepaid inference unavailable", 503)
		return
	}
	id := operation(g, body)
	if i.reserve(ctx, org, g, id, "inference") != nil {
		http.Error(w, "insufficient inference credits or repeated call", 402)
		return
	}
	var r receipt
	if i.gateway(ctx, "/"+id, body, &r) != nil || i.record(ctx, org, id, r) != nil || r.Status != "settled" {
		http.Error(w, "inference not completed", 502)
		return
	}
	if err := streamCompletion(w, r.Completion); err != nil {
		http.Error(w, "missing completion", 502)
	}
}

// pi-ai expects a stream. Emit one complete delta only after settlement.
func streamCompletion(w http.ResponseWriter, raw []byte) error {
	var c struct {
		ID, Model string
		Created   int64
		Usage     json.RawMessage
		Choices   []struct {
			Message map[string]any
			Finish  string `json:"finish_reason"`
		}
	}
	if json.Unmarshal(raw, &c) != nil || c.Model != prepaidModel || len(c.Choices) != 1 || c.Choices[0].Message == nil {
		return errInference
	}
	choice := c.Choices[0]
	calls, _ := choice.Message["tool_calls"].([]any)
	for n, v := range calls {
		call, ok := v.(map[string]any)
		if !ok {
			return errInference
		}
		call["index"] = n
	}
	chunk, _ := json.Marshal(map[string]any{"object": "chat.completion.chunk", "id": c.ID, "model": c.Model, "created": c.Created, "usage": c.Usage, "choices": []any{map[string]any{"index": 0, "delta": choice.Message, "finish_reason": choice.Finish}}})
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	return nil
}
