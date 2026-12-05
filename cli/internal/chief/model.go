package chief

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// A chief thinks by calling its model's API directly: one request holds the whole conversation, and the
// answer is text, tool calls, or both. Two wire formats cover every provider: Anthropic's Messages API,
// and the OpenAI-compatible chat completions that OpenAI, Google, OpenRouter, and any endpoint of an
// org's own all speak.

// call is one tool call the model made.
type call struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

// msg is one entry of a chief's conversation: a message to it, what the model said, or what a tool
// returned. It is what the conversation's log holds.
type msg struct {
	// Role is user, assistant, or tool.
	Role string `json:"role"`
	// Job is, on a user message, the ID of the job it is: sending a message twice runs it once.
	Job  string `json:"job,omitempty"`
	Text string `json:"text,omitempty"`
	// Calls are the tools an assistant message calls.
	Calls []call `json:"calls,omitempty"`
	// Call is the call a tool message answers, and Name its tool; Failed says the tool refused or failed.
	Call   string    `json:"call,omitempty"`
	Name   string    `json:"name,omitempty"`
	Failed bool      `json:"failed,omitempty"`
	At     time.Time `json:"at,omitzero"`
}

// toolDef is a tool as the model is told of it.
type toolDef struct {
	Name, Description string
	// Schema is the JSON schema of its arguments.
	Schema map[string]any
}

// reply is what the model answered.
type reply struct {
	Text  string
	Calls []call
}

// modelRequestTimeout bounds one request to the model.
const modelRequestTimeout = 5 * time.Minute

// maxOutput is the most tokens the model may write in one answer.
const maxOutput = 8192

// chat sends the conversation to the model and returns its answer.
func (e *Ext) chat(ctx context.Context, m Model, key, system string, msgs []msg, tools []toolDef) (reply, error) {
	hc := e.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	var url string
	var body any
	h := http.Header{"Content-Type": {"application/json"}}
	var parse func([]byte) (reply, error)
	if m.Provider == "anthropic" {
		url = strings.TrimRight(m.endpoint(), "/") + "/v1/messages"
		body = anthropicBody(m.Model, system, msgs, tools)
		h.Set("x-api-key", key)
		h.Set("anthropic-version", "2023-06-01")
		parse = parseAnthropic
	} else {
		url = completionsURL(m)
		body = openAIBody(m.Model, system, msgs, tools)
		h.Set("Authorization", "Bearer "+key)
		parse = parseOpenAI
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return reply{}, err
	}
	var last error
	for try := 0; try < 3; try++ {
		if try > 0 && !pause(ctx, time.Duration(try)*2*time.Second) {
			return reply{}, ctx.Err()
		}
		rctx, cancel := context.WithTimeout(ctx, modelRequestTimeout)
		req, err := http.NewRequestWithContext(rctx, "POST", url, bytes.NewReader(raw))
		if err != nil {
			cancel()
			return reply{}, err
		}
		req.Header = h.Clone()
		resp, err := hc.Do(req)
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				return reply{}, ctx.Err()
			}
			last = err
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		cancel()
		if err != nil {
			last = err
			continue
		}
		switch {
		case resp.StatusCode == 429 || resp.StatusCode >= 500:
			last = fmt.Errorf("%s answered %d: %s", m.Provider, resp.StatusCode, oneLine(string(data), 300))
			continue
		case resp.StatusCode != 200:
			return reply{}, fmt.Errorf("%s answered %d: %s", m.Provider, resp.StatusCode, oneLine(string(data), 300))
		}
		return parse(data)
	}
	return reply{}, last
}

// completionsURL is where an OpenAI-compatible provider takes chat completions.
func completionsURL(m Model) string {
	base := strings.TrimRight(m.endpoint(), "/")
	switch {
	case m.Provider == custom:
		return base + "/chat/completions"
	case m.Provider == "google":
		return base + "/v1beta/openai/chat/completions"
	case m.Provider == "openrouter":
		return base + "/api/v1/chat/completions"
	}
	return base + "/v1/chat/completions"
}

func anthropicBody(model, system string, msgs []msg, tools []toolDef) map[string]any {
	var out []map[string]any
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		switch m.Role {
		case "user":
			out = append(out, map[string]any{"role": "user", "content": m.Text})
		case "assistant":
			var blocks []map[string]any
			if m.Text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": m.Text})
			}
			for _, c := range m.Calls {
				blocks = append(blocks, map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": inputOf(c.Args)})
			}
			if len(blocks) == 0 {
				blocks = append(blocks, map[string]any{"type": "text", "text": "(nothing)"})
			}
			out = append(out, map[string]any{"role": "assistant", "content": blocks})
		case "tool":
			// Results of one assistant message's calls go in one user message.
			var blocks []map[string]any
			for ; i < len(msgs) && msgs[i].Role == "tool"; i++ {
				blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": msgs[i].Call, "content": msgs[i].Text, "is_error": msgs[i].Failed})
			}
			i--
			out = append(out, map[string]any{"role": "user", "content": blocks})
		}
	}
	body := map[string]any{"model": model, "max_tokens": maxOutput, "system": system, "messages": out}
	if len(tools) > 0 {
		var defs []map[string]any
		for _, t := range tools {
			defs = append(defs, map[string]any{"name": t.Name, "description": t.Description, "input_schema": t.Schema})
		}
		body["tools"] = defs
	}
	return body
}

func inputOf(args json.RawMessage) any {
	if len(args) == 0 {
		return map[string]any{}
	}
	return args
}

func parseAnthropic(data []byte) (reply, error) {
	var res struct {
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		Error *struct{ Message string } `json:"error"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return reply{}, fmt.Errorf("the model's answer is not JSON: %v", err)
	}
	if res.Error != nil {
		return reply{}, errors.New(res.Error.Message)
	}
	var out reply
	for _, b := range res.Content {
		switch b.Type {
		case "text":
			out.Text += b.Text
		case "tool_use":
			out.Calls = append(out.Calls, call{ID: b.ID, Name: b.Name, Args: b.Input})
		}
	}
	return out, nil
}

func openAIBody(model, system string, msgs []msg, tools []toolDef) map[string]any {
	out := []map[string]any{{"role": "system", "content": system}}
	for _, m := range msgs {
		switch m.Role {
		case "user":
			out = append(out, map[string]any{"role": "user", "content": m.Text})
		case "assistant":
			a := map[string]any{"role": "assistant", "content": m.Text}
			if len(m.Calls) > 0 {
				var calls []map[string]any
				for _, c := range m.Calls {
					args := string(c.Args)
					if args == "" {
						args = "{}"
					}
					calls = append(calls, map[string]any{"id": c.ID, "type": "function", "function": map[string]any{"name": c.Name, "arguments": args}})
				}
				a["tool_calls"] = calls
			}
			out = append(out, a)
		case "tool":
			out = append(out, map[string]any{"role": "tool", "tool_call_id": m.Call, "content": m.Text})
		}
	}
	body := map[string]any{"model": model, "messages": out}
	if len(tools) > 0 {
		var defs []map[string]any
		for _, t := range tools {
			defs = append(defs, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": t.Schema}})
		}
		body["tools"] = defs
	}
	return body
}

func parseOpenAI(data []byte) (reply, error) {
	var res struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct{ Message string } `json:"error"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return reply{}, fmt.Errorf("the model's answer is not JSON: %v", err)
	}
	if res.Error != nil {
		return reply{}, errors.New(res.Error.Message)
	}
	if len(res.Choices) == 0 {
		return reply{}, errors.New("the model's answer has no choices")
	}
	m := res.Choices[0].Message
	out := reply{Text: m.Content}
	for _, c := range m.ToolCalls {
		out.Calls = append(out.Calls, call{ID: c.ID, Name: c.Function.Name, Args: json.RawMessage(c.Function.Arguments)})
	}
	return out, nil
}

// check asks the model one short question, to find a wrong key, model, or endpoint when a chief is made
// rather than when someone first messages it.
func (e *Ext) check(ctx context.Context, m Model, key string) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	_, err := e.chat(ctx, m, key, "Reply with the single word OK.", []msg{{Role: "user", Text: "Say OK"}}, nil)
	if ctx.Err() != nil {
		return errors.New("the model did not answer within 90 seconds")
	}
	return err
}

// oneLine squeezes s onto one line of at most n characters.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
