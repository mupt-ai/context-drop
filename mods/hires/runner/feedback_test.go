package runner

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/mods/hires/worker"
)

type feedbackRelay struct {
	tools  int
	finish api.FinishInput
}

func (f *feedbackRelay) Invoke(method string, raw json.RawMessage) (json.RawMessage, error) {
	switch method {
	case api.ClaimMethod:
		return json.Marshal(api.Work{Model: "fixture", ExpiresAt: time.Now().Add(time.Minute), Tools: []api.Grant{{Method: "slack.history", Target: "T/C"}}})
	case "hires.tool":
		f.tools++
		return json.Marshal(api.Observation{Status: "read_failed", Text: "Read temporarily unavailable."})
	case api.FinishMethod:
		return json.RawMessage("{}"), json.Unmarshal(raw, &f.finish)
	}
	return nil, errors.New("unexpected invocation")
}

func TestModelReadFeedback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []message }
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) < 2 {
			t.Error("missing conversation")
			return
		}
		content := `{"method":"slack.history","target":"T/C"}`
		if !strings.Contains(req.Messages[0].Content, "read_failed") {
			t.Error("missing recovery instructions")
		}
		if len(req.Messages) > 2 {
			if len(req.Messages) != 4 || !strings.Contains(req.Messages[3].Content, `"status":"read_failed"`) {
				t.Error("missing feedback")
			}
			content = `{"reply":"History unavailable","memory":"No history"}`
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": message{Role: "assistant", Content: content}}}})
	}))
	defer srv.Close()
	run, err := newModel(srv.URL, "fixture", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := new(feedbackRelay)
	if _, err := worker.RunOne(t.Context(), f, "fixture", run); err != nil || f.tools != 1 || f.finish.Failed || f.finish.Reply != "History unavailable" {
		t.Fatal(f, err)
	}
}
