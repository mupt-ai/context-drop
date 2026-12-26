package orgserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/llm"
	"contextdrop.dev/context-drop/internal/pool"
)

// A server with a model names a machine's agents for it, under the server's own instructions; one with
// none says so, and the machine names them itself.
func TestTheServersModelNamesAMachinesAgents(t *testing.T) {
	o := newOrg(t)
	m, err := pool.Join(context.Background(), nil, o.srv.URL, o.token, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	laptop := pool.Client{Membership: m}

	var perr *pool.Error
	if _, err := laptop.Name(context.Background(), "what the agent is doing"); !errors.As(err, &perr) || perr.Code != "unsupported" {
		t.Fatalf("with no model: %v", err)
	}

	var asked []map[string]string
	openai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Messages []map[string]string `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		asked = in.Messages
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": "Slack read receipts"}}}})
	}))
	defer openai.Close()
	model := llm.New("sk-test", "gpt-6-luna")
	model.Base = openai.URL
	o.server.Model = model

	name, err := laptop.Name(context.Background(), "what the agent is doing")
	if err != nil || name != "Slack read receipts" {
		t.Fatalf("named %q, %v", name, err)
	}
	if len(asked) != 2 || asked[0]["content"] != agents.NameSystem || asked[1]["content"] != "what the agent is doing" {
		t.Fatalf("the model was asked %v", asked)
	}
}
