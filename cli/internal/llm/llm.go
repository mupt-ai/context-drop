// Package llm is the org server's one small language model, for quick decisions such as whether a
// person's Slack message is only a question. It is optional: with no key, New returns nil.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// DefaultModel is the OpenAI model Complete uses when CONTEXT_DROP_LLM_MODEL is unset.
const DefaultModel = "gpt-6-luna"

// DecisionModel is the one model OpenAI's Decisions API takes.
const DecisionModel = "gpt-6-luna"

// Client completes a prompt with OpenAI's chat completions API.
type Client struct {
	Key   string
	Model string
	// Base is the API base; empty means api.openai.com.
	Base string
	HTTP *http.Client
}

// New returns a client for key, or nil when key is empty.
func New(key, model string) *Client {
	if key == "" {
		return nil
	}
	if model == "" {
		model = DefaultModel
	}
	return &Client{Key: key, Model: model}
}

// Complete returns the model's reply to prompt under the system instructions.
func (c *Client) Complete(ctx context.Context, system, prompt string) (string, error) {
	raw, err := c.post(ctx, "chat/completions", map[string]any{
		"model": c.Model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": prompt},
		},
	})
	if err != nil {
		return "", err
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("openai: no choices")
	}
	return out.Choices[0].Message.Content, nil
}

// Decide asks OpenAI's Decisions API how likely it is that instructions, a yes-or-no condition,
// hold for input, and returns that probability, from 0 to 1.
func (c *Client) Decide(ctx context.Context, input, instructions string) (float64, error) {
	raw, err := c.post(ctx, "decisions", map[string]any{
		"model": DecisionModel,
		"input": input,
		"questions": []map[string]any{
			{"type": "predicate", "name": "q", "instructions": instructions},
		},
	})
	if err != nil {
		return 0, err
	}
	var out struct {
		Answers []struct {
			Type        string  `json:"type"`
			Probability float64 `json:"probability"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return 0, err
	}
	if len(out.Answers) == 0 {
		return 0, fmt.Errorf("openai: no answer")
	}
	if a := out.Answers[0]; a.Type != "predicate" {
		return 0, fmt.Errorf("openai: answer is a %s", a.Type)
	}
	return out.Answers[0].Probability, nil
}

func (c *Client) post(ctx context.Context, path string, body any) ([]byte, error) {
	base := c.Base
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(base, "/")+"/"+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("openai: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}
