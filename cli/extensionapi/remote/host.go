package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

// HostClient calls the Context Drop org server's HTTP Host API (/v1/ext-host/*) using
// a signed `cde_` token or static `cdet_` org extension token.
type HostClient struct {
	baseURL string
	token   string
	client  *http.Client
}

// NewHostClient creates a HostClient pointing at the org server baseURL with bearer token.
func NewHostClient(baseURL, token string, client *http.Client) *HostClient {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &HostClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		token:   token,
		client:  client,
	}
}

func (h *HostClient) post(ctx context.Context, path string, in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.baseURL+"/v1/ext-host/"+strings.TrimPrefix(path, "/"), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var fail struct {
			Error *extensionapi.Error `json:"error"`
		}
		if json.Unmarshal(data, &fail) == nil && fail.Error != nil && fail.Error.Message != "" {
			return fail.Error
		}
		return fmt.Errorf("host API %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Deliver pushes a message into an agent's session as its next prompt (requires need: deliver).
func (h *HostClient) Deliver(ctx context.Context, org, agent, text, from string) error {
	return h.post(ctx, "deliver", map[string]any{"org": org, "agent": agent, "text": text, "from": from}, nil)
}

// DeliverWatched pushes a message into an agent's session with watch metadata and optional attachments (requires need: deliver).
func (h *HostClient) DeliverWatched(ctx context.Context, org, agent, text, from string, watch extensionapi.Watch, files ...extensionapi.Attachment) error {
	return h.post(ctx, "deliver", map[string]any{
		"org": org, "agent": agent, "text": text, "from": from, "watch": watch, "attachments": files,
	}, nil)
}

// Ask queries a copy of an agent without interrupting it (requires need: ask).
func (h *HostClient) Ask(ctx context.Context, org, agent, question, from string) (string, error) {
	var res struct {
		Answer string `json:"answer"`
	}
	err := h.post(ctx, "ask", map[string]any{"org": org, "agent": agent, "question": question, "from": from}, &res)
	return res.Answer, err
}

// Address resolves an agent address (such as agent-ops) to its full ID (requires need: address).
func (h *HostClient) Address(ctx context.Context, org, address string) (string, error) {
	var res struct {
		ID string `json:"id"`
	}
	err := h.post(ctx, "address", map[string]any{"org": org, "address": address}, &res)
	return res.ID, err
}

// AgentName returns an agent's human-readable display name (requires need: agent_name).
func (h *HostClient) AgentName(ctx context.Context, org, agent string) (string, error) {
	var res struct {
		Name string `json:"name"`
	}
	err := h.post(ctx, "agent-name", map[string]any{"org": org, "agent": agent}, &res)
	return res.Name, err
}

// CheckApproval verifies or initiates an owner approval for a privileged action (requires need: approvals).
func (h *HostClient) CheckApproval(ctx context.Context, org, machine, action, subject, what, approvalHeader string) (bool, error) {
	var res struct {
		Approved bool `json:"approved"`
	}
	err := h.post(ctx, "approvals/check", map[string]any{
		"org": org, "machine": machine, "action": action, "subject": subject, "what": what, "approval_header": approvalHeader,
	}, &res)
	return res.Approved, err
}

// AppendEntry appends an entry to the extension's per-org log (requires need: entries).
func (h *HostClient) AppendEntry(ctx context.Context, org, logName string, e extensionapi.Entry) error {
	return h.post(ctx, "entries/append", map[string]any{
		"org": org, "log": logName, "seq": e.Seq, "id": e.ID, "data": e.Data,
	}, nil)
}

// ListEntries returns entries from seq >= from (requires need: entries).
func (h *HostClient) ListEntries(ctx context.Context, org, logName string, from int64) ([]extensionapi.Entry, error) {
	var res struct {
		Entries []extensionapi.Entry `json:"entries"`
	}
	err := h.post(ctx, "entries/list", map[string]any{"org": org, "log": logName, "from": from}, &res)
	return res.Entries, err
}

// TrimEntries deletes entries with seq < before (requires need: entries).
func (h *HostClient) TrimEntries(ctx context.Context, org, logName string, before int64) error {
	return h.post(ctx, "entries/trim", map[string]any{"org": org, "log": logName, "before": before}, nil)
}

// GetState loads the extension's per-org JSON state into v (requires need: state).
func (h *HostClient) GetState(ctx context.Context, org string, v any) (bool, error) {
	var res struct {
		Found bool            `json:"found"`
		Data  json.RawMessage `json:"data"`
	}
	if err := h.post(ctx, "state/get", map[string]any{"org": org}, &res); err != nil {
		return false, err
	}
	if !res.Found || len(res.Data) == 0 {
		return false, nil
	}
	return true, json.Unmarshal(res.Data, v)
}

// PutState saves the extension's per-org JSON state (requires need: state).
func (h *HostClient) PutState(ctx context.Context, org string, v any) error {
	return h.post(ctx, "state/put", map[string]any{"org": org, "data": v}, nil)
}

// Once reports whether id has never been seen before across servers (requires need: state).
func (h *HostClient) Once(ctx context.Context, id string) (bool, error) {
	var res struct {
		First bool `json:"first"`
	}
	err := h.post(ctx, "once", map[string]any{"id": id}, &res)
	return res.First, err
}

// Claim claims a unique external key (such as a workspace ID) for org (requires need: state).
func (h *HostClient) Claim(ctx context.Context, org, key string) error {
	return h.post(ctx, "claim", map[string]any{"org": org, "key": key}, nil)
}

// Release releases a claimed key for org (requires need: state).
func (h *HostClient) Release(ctx context.Context, org, key string) error {
	return h.post(ctx, "release", map[string]any{"org": org, "key": key}, nil)
}

func (h *HostClient) FollowUp(ctx context.Context, req extensionapi.FollowUpRequest) error {
	return h.post(ctx, "follow-up", req, nil)
}
