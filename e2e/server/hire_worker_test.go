package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/e2e/internal/harness"
	hires "contextdrop.dev/context-drop/mods/hires/api"
)

func testHireWorker(t *testing.T, origin string, call func(string, any, any)) {
	bin := harness.Build(t, "../../cmd/cdrop-hire-worker")
	var h hires.Hire
	call("hires.create", hires.CreateInput{Name: "Bundled", Model: "fixture", Instructions: "Keep notes."}, &h)
	id := hires.ByID{ID: h.ID}
	var key string
	call("hires.workerKey", id, &key)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string
			Messages []struct{ Role, Content string }
		}
		if r.Method != "POST" || r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer synthetic" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "fixture" || len(body.Messages) != 2 || !strings.Contains(body.Messages[0].Content, "Keep notes.") {
			t.Error("unexpected model request")
			return
		}
		var input map[string]string
		if json.Unmarshal([]byte(body.Messages[1].Content), &input) != nil || len(input) != 2 {
			t.Error("unexpected user message")
			return
		}
		n := calls.Add(1)
		reply := "saved"
		switch n {
		case 1, 2:
			if input["message"] != "remember apple" || input["memory"] != "" {
				t.Error("unexpected initial job")
			}
			if n == 1 {
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				reply = "stale"
			}
		case 3:
			if input["message"] != "fail" {
				t.Error("missing failure turn")
			}
			http.Error(w, "synthetic failure", 503)
			return
		case 4:
			if input["message"] != "what fruit?" || input["memory"] != "apple" {
				t.Error("memory lost")
			}
			reply = "apple"
		default:
			t.Error("unexpected extra model call")
			return
		}
		content, _ := json.Marshal(map[string]string{"reply": reply, "memory": "apple"})
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(content)}}}})
	}))
	defer provider.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(bin, "cdrop-hire-worker"))
	cmd.Env = []string{"SERVER_URL=" + origin, "HIRE_ID=" + h.ID, "HIRE_WORKER_KEY=" + key, "HIRE_MODEL=fixture", "HIRE_MODEL_URL=" + provider.URL + "/chat/completions", "HIRE_MODEL_KEY=synthetic"}
	var logs bytes.Buffer
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var exit error
	go func() { exit = cmd.Wait(); close(done) }()
	defer func() {
		cancel()
		<-done
		if t.Failed() {
			t.Log(logs.String())
		}
	}()
	for _, text := range []string{"remember apple", "fail", "what fruit?"} {
		call("hires.send", hires.SendInput{ID: h.ID, Text: text}, new(hires.Turn))
	}
	select {
	case <-started:
	case <-done:
		t.Fatal("worker exited", exit)
	case <-ctx.Done():
		t.Fatal("worker never woke")
	}
	call("hires.pause", id, &h)
	close(release)
	call("hires.resume", id, &h)
	for h.Finished < 3 {
		select {
		case <-done:
			t.Fatal("premature exit", exit)
		case <-time.After(50 * time.Millisecond):
		}
		call("hires.get", id, &h)
	}
	var turns []hires.Turn
	call("hires.history", hires.HistoryInput{ID: h.ID}, &turns)
	if len(turns) != 3 || turns[0].Reply != "saved" || turns[1].Status != "failed" || turns[2].Reply != "apple" || calls.Load() != 4 {
		t.Fatal(turns, calls.Load())
	}
	var memory hires.Memory
	call("hires.readMemory", id, &memory)
	if memory.Revision != 2 || memory.Text != "apple" {
		t.Fatal(memory)
	}
	call("hires.fire", id, &h)
	<-done
	var status *exec.ExitError
	if ctx.Err() != nil || !errors.As(exit, &status) || !strings.Contains(logs.String(), "expired or revoked") || strings.Contains(logs.String(), key) {
		t.Fatal("expected worker to exit on revocation", exit)
	}
}
