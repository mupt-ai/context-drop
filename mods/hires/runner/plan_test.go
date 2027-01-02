package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/hires/api"
)

// Exercise startup, claim routing, tool feedback and finish over the actual
// worker transport. No subscription credential belongs in this process.
func TestPlanWorker(t *testing.T) {
	const hire = "00000000-0000-0000-0000-000000000001"
	const lease = "00000000-0000-0000-0000-000000000002"
	const model = "plan:00000000-0000-0000-0000-000000000003:fixture"
	const toolCall = `{"method":"slack.history","target":"T/C"}`
	for _, tc := range []struct {
		name, external, failure string
		wantFailed              bool
		wantCompletions         int
		wantTools               int
	}{
		{name: "plan only", wantCompletions: 2, wantTools: 1},
		{name: "configured external ignored", external: "other", wantCompletions: 2, wantTools: 1},
		{name: "matching external ignored", external: model, wantCompletions: 2, wantTools: 1},
		{name: "relay failure never falls back", external: model, failure: "relay", wantFailed: true, wantCompletions: 2, wantTools: 1},
		{name: "invalid relay envelope", external: model, failure: "envelope", wantFailed: true, wantCompletions: 2, wantTools: 1},
		{name: "missing text", external: model, failure: "missing", wantFailed: true, wantCompletions: 2, wantTools: 1},
		{name: "oversized text", external: model, failure: "oversized", wantFailed: true, wantCompletions: 2, wantTools: 1},
		{name: "invalid answer", external: model, failure: "answer", wantFailed: true, wantCompletions: 2, wantTools: 1},
		{name: "tool limit", failure: "loop", wantFailed: true, wantCompletions: 5, wantTools: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims, completions, tools, externalCalls := 0, 0, 0, 0
			var finished []api.FinishInput
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/invoke" {
					externalCalls++
					http.Error(w, "unexpected external request", http.StatusBadRequest)
					return
				}
				var req struct {
					Name  string          `json:"name"`
					Input json.RawMessage `json:"input"`
				}
				if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil {
					t.Error("invalid relay request")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				var result any
				switch req.Name {
				case api.ClaimMethod:
					claims++
					if claims > 1 {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					result = api.Work{
						Model: model, Lease: lease, ExpiresAt: time.Now().Add(2 * time.Minute),
						Instructions: "Use the supplied history.", Memory: api.Memory{Text: "earlier facts"},
						Turn:  api.Turn{ID: hire, Sender: "human", Text: "new question", Guidance: "correction"},
						Tools: []api.Grant{{Method: "slack.history", Target: "T/C"}},
					}
				case "hires.planComplete":
					completions++
					var in struct {
						ID       string    `json:"id"`
						Lease    string    `json:"lease"`
						Messages []message `json:"messages"`
					}
					dec := json.NewDecoder(strings.NewReader(string(req.Input)))
					dec.DisallowUnknownFields()
					if dec.Decode(&in) != nil || in.ID != hire || in.Lease != lease || len(in.Messages) != 2*completions {
						t.Error("completion must contain only the leased hire and conversation")
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					if in.Messages[0].Role != "system" || !strings.Contains(in.Messages[0].Content, "Use the supplied history.") || in.Messages[1].Role != "user" {
						t.Error("missing instructions or user input")
					}
					var input struct {
						Memory, Message, Guidance string
						Tools                     []api.Grant
					}
					if json.Unmarshal([]byte(in.Messages[1].Content), &input) != nil || input.Memory != "earlier facts" || input.Message != "new question" || input.Guidance != "correction" || len(input.Tools) != 1 || input.Tools[0].Method != "slack.history" {
						t.Error("lost turn context or grants")
					}
					for i := 2; i < len(in.Messages); i += 2 {
						if in.Messages[i] != (message{Role: "assistant", Content: toolCall}) || in.Messages[i+1].Role != "user" || !strings.Contains(in.Messages[i+1].Content, `"status":"read_failed"`) {
							t.Error("lost tool request or feedback")
						}
					}
					content := toolCall
					if completions > 1 {
						content = `{"reply":"History unavailable","memory":"No history"}`
						switch tc.failure {
						case "relay":
							json.NewEncoder(w).Encode(map[string]any{"op": "result", "error": map[string]string{"code": "unavailable", "message": "private provider diagnostic"}})
							return
						case "envelope":
							result = map[string]any{"text": 42}
						case "missing":
							result = map[string]any{}
						case "oversized":
							content = strings.Repeat("x", 98305)
						case "answer":
							content = `{"reply":"unfinished"}`
						case "loop":
							content = toolCall
						}
					}
					if result == nil {
						result = map[string]string{"text": content}
					}
				case "hires.tool":
					var in api.ToolInput
					if json.Unmarshal(req.Input, &in) != nil || in.ID != hire || in.Lease != lease || in.Step != tools || in.Method != "slack.history" || in.Target != "T/C" {
						t.Error("tool lease, step or grant changed")
					}
					tools++
					result = api.Observation{Status: "read_failed", Text: "Read temporarily unavailable."}
				case api.FinishMethod:
					var in api.FinishInput
					if json.Unmarshal(req.Input, &in) != nil {
						t.Error("invalid finish")
					}
					finished = append(finished, in)
					status := "completed"
					if in.Failed {
						status = "failed"
					}
					result = api.Turn{ID: hire, Status: status, Reply: in.Reply}
				default:
					t.Errorf("unexpected relay method %s", req.Name)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"op": "result", "result": result})
			}))
			defer srv.Close()
			cfg := map[string]string{"HIRE_ID": hire, "SERVER_URL": srv.URL, "HIRE_WORKER_KEY": "synthetic"}
			if tc.external != "" {
				cfg["HIRE_MODEL_URL"], cfg["HIRE_MODEL"] = srv.URL+"/model", tc.external
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := Run(ctx, func(name string) string { return cfg[name] })
			srv.Close() // Join handlers before inspecting their observations.
			if err == nil || err.Error() != "worker credential expired or revoked" {
				t.Fatal("worker did not finish and return to polling", err)
			}
			want := api.FinishInput{ID: hire, Lease: lease, Failed: tc.wantFailed}
			if !tc.wantFailed {
				want.Reply, want.Memory = "History unavailable", "No history"
			}
			if claims != 2 || completions != tc.wantCompletions || tools != tc.wantTools || externalCalls != 0 || len(finished) != 1 || finished[0] != want {
				t.Fatalf("claims=%d completions=%d tools=%d external=%d finish=%+v", claims, completions, tools, externalCalls, finished)
			}
		})
	}
}
