package billing

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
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
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/billing/internal/identity"
)

var errMissing = errors.New("missing operation")

const routingURL = "https://routing.dari.dev/v1"
const gatewayModel = "openai/" + prepaidModel
const prepaidModel = "gpt-6-luna"
const holdMicros = 265572
const maxBody = 524288

func (i *Inference) requestGateway(ctx context.Context, path string, body []byte, headers http.Header, out any) (http.Header, error) {
	method := "GET"
	if body != nil {
		method = "POST"
	}
	req, err := http.NewRequestWithContext(ctx, method, routingURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if headers != nil {
		req.Header = headers
	}
	req.Header.Set("Authorization", "Bearer "+i.gatewayKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := i.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return nil, errMissing
	}
	if resp.StatusCode != 200 {
		return nil, errInference
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return nil, errInference
	}
	return resp.Header, json.Unmarshal(raw, out)
}

func (i *Inference) gateway(ctx context.Context, path string, body []byte, out any) error {
	_, err := i.requestGateway(ctx, "/prepaid"+path, body, nil, out)
	return err
}

// A plain completion or usage counters aren't a receipt. Only accept the
// winner's unique, bounded cost headers; otherwise reconcile by operation ID.
func (i *Inference) dispatch(ctx context.Context, id string, body []byte) (receipt, error) {
	headers := make(http.Header)
	headers.Set("X-Dari-Prepaid-Id", id)
	headers.Set("X-Dari-Max-Cost-Microusd", strconv.Itoa(holdMicros))
	var reply json.RawMessage
	h, err := i.requestGateway(ctx, "/chat/completions", body, headers, &reply)
	if err != nil {
		return receipt{}, err
	}
	ids, costs := h.Values("X-Dari-Prepaid-Id"), h.Values("X-Dari-Cost-Microusd")
	if len(ids) != 1 || ids[0] != id || len(costs) != 1 {
		return receipt{}, errInference
	}
	cost, err := strconv.ParseInt(costs[0], 10, 64)
	if err != nil || cost <= 0 || cost > holdMicros || strconv.FormatInt(cost, 10) != costs[0] {
		return receipt{}, errInference
	}
	return receipt{ID: id, Status: "settled", Cost: &cost, Completion: reply}, nil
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
	return i.gateway(ctx, "", nil, &caps) == nil && caps.Model == gatewayModel && caps.Tokens == 4096 && caps.Bytes == maxBody && caps.Limit == holdMicros
}

type receipt struct {
	ID, Status string
	Cost       *int64          `json:"cost_microusd"`
	Completion json.RawMessage `json:"-"`
}

func (i *Inference) record(ctx context.Context, org identity.Org, id string, r receipt) error {
	if r.ID != id || r.Cost == nil || !(r.Status == "settled" && *r.Cost > 0 || (r.Status == "rejected" || r.Status == "waived") && *r.Cost == 0) {
		return errInference
	}
	var sealed string
	if r.Status == "settled" && len(r.Completion) > 0 {
		box, err := i.replyCipher()
		if err != nil {
			return err
		}
		sealed = base64.RawStdEncoding.EncodeToString(box.Seal(nil, nil, r.Completion, []byte(id)))
	}
	return i.settle(ctx, org, id, r.Cost, sealed)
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
		return i.settle(ctx, o, id, &zero, "")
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
	cleanup := time.NewTicker(time.Minute)
	defer cleanup.Stop()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-cleanup.C:
			if _, err := i.db.ExecContext(ctx, `DELETE FROM inference_replies WHERE expires<=?`, time.Now().Unix()); err != nil {
				slog.Warn("prepaid reply cleanup failed")
			}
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
	out := map[string]any{"messages": in.Messages, "model": gatewayModel, "max_completion_tokens": 4096}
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

// The gateway returns a completion only to the dispatch winner. A short-lived,
// encrypted copy lets the same active turn retry after losing its HTTP response.
func (i *Inference) replyCipher() (cipher.AEAD, error) {
	key := sha256.Sum256([]byte("prepaid-reply-v1:" + i.signingKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (i *Inference) replay(ctx context.Context, g grant, id string) ([]byte, error) {
	var sealed string
	err := i.db.QueryRowContext(ctx, `SELECT sealed FROM inference_replies WHERE operation=? AND expires>? AND EXISTS (
 SELECT 1 FROM inference_calls WHERE operation=? AND org=? AND hire=? AND kind='computer' AND cost IS NULL)`, id, time.Now().Unix(), g.Hold, g.Org, g.Hire).Scan(&sealed)
	if err != nil {
		return nil, err
	}
	data, err := base64.RawStdEncoding.DecodeString(sealed)
	if err != nil {
		return nil, err
	}
	box, err := i.replyCipher()
	if err != nil {
		return nil, err
	}
	return box.Open(nil, nil, data, []byte(id))
}

func (i *Inference) Chat(w http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	g, org, err := i.authorize(ctx, req.Header.Get("Authorization"))
	if err != nil || g.Hire == "probe" {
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
	id := operation(g, body)
	if cached, err := i.replay(ctx, g, id); err == nil {
		if streamCompletion(w, cached) != nil {
			http.Error(w, "missing completion", 502)
		}
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "reply unavailable", 503)
		return
	}
	if !i.Ready(ctx) {
		http.Error(w, "prepaid inference unavailable", 503)
		return
	}
	if i.reserve(ctx, org, g, id, "inference") != nil {
		http.Error(w, "insufficient inference credits or repeated call", 402)
		return
	}
	// Once committed, finish receipt and reply storage even if the worker disconnects.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 130*time.Second)
	defer cancel()
	r, err := i.dispatch(ctx, id, body)
	if err != nil || i.record(ctx, org, id, r) != nil {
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
	if json.Unmarshal(raw, &c) != nil || c.Model != gatewayModel || len(c.Choices) != 1 || c.Choices[0].Message == nil {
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
	chunk, _ := json.Marshal(map[string]any{"object": "chat.completion.chunk", "id": c.ID, "model": prepaidModel, "created": c.Created, "usage": c.Usage, "choices": []any{map[string]any{"index": 0, "delta": choice.Message, "finish_reason": choice.Finish}}})
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	return nil
}
