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

	"contextdrop.dev/context-drop/extensionapi"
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
	p, err := c.DecideAll(ctx, input, []Question{{Name: "q", Instructions: instructions}})
	return p["q"], err
}

// Question is one yes-or-no condition DecideAll weighs, under a name its answer comes back by.
type Question = extensionapi.ModelQuestion

// DecideAll asks OpenAI's Decisions API, in one call, how likely each question is to hold for input,
// and returns the probabilities by name. It fails unless every question is answered.
func (c *Client) DecideAll(ctx context.Context, input string, questions []Question) (map[string]float64, error) {
	qs := make([]map[string]any, len(questions))
	for i, q := range questions {
		qs[i] = map[string]any{"type": "predicate", "name": q.Name, "instructions": q.Instructions}
	}
	raw, err := c.post(ctx, "decisions", map[string]any{"model": DecisionModel, "input": input, "questions": qs})
	if err != nil {
		return nil, err
	}
	var out struct {
		Answers []struct {
			Type        string  `json:"type"`
			Name        string  `json:"name"`
			Probability float64 `json:"probability"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	p := make(map[string]float64, len(questions))
	for _, a := range out.Answers {
		if a.Type != "predicate" {
			return nil, fmt.Errorf("openai: %s is answered by a %s", a.Name, a.Type)
		}
		p[a.Name] = a.Probability
	}
	for _, q := range questions {
		if _, ok := p[q.Name]; !ok {
			return nil, fmt.Errorf("openai: no answer to %s", q.Name)
		}
	}
	return p, nil
}

func (c *Client) endpoint(path string) string {
	base := c.Base
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	return strings.TrimRight(base, "/") + "/" + path
}

func (c *Client) post(ctx context.Context, path string, body any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.endpoint(path), bytes.NewReader(b))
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
