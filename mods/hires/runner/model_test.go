package runner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/hires/worker"
)

func TestPlanOnlyModelBoundary(t *testing.T) {
	run, err := newModel("", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"", "external", "plan:00000000-0000-0000-0000-000000000001:fixture"} {
		// No external configuration, or no live plan lease: neither may run.
		if got, err := run(t.Context(), worker.Job{Model: model}); err == nil || got != (worker.Result{}) {
			t.Fatal(model, got, err)
		}
	}
}

func TestProviderBoundary(t *testing.T) {
	for _, endpoint := range []string{"", "http://example.com", "https://user@example.com", "https://example.com?", "https://example.com?token=x"} {
		if _, err := newModel(endpoint, "fixture", "", nil); err == nil {
			t.Fatal(endpoint)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/unexpected", 307)
			return
		case "/oversized":
			w.Write([]byte(strings.Repeat(" ", 1<<20)))
		case "/unexpected":
			t.Error("request escaped configured model")
			return
		}
		content := `{"reply":"ok","memory":"saved"}`
		finish := "stop"
		switch r.URL.Path {
		case "/incomplete":
			finish = "length"
		case "/blank":
			content = `{"reply":"ok","memory":" "}`
		case "/nul":
			content = `{"reply":"ok","memory":"x\u0000"}`
		case "/long":
			content = `{"reply":"` + strings.Repeat("a", 8193) + `","memory":"ok"}`
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": finish, "message": message{Role: "assistant", Content: content}}}})
	}))
	defer srv.Close()
	for _, path := range []string{"/redirect", "/oversized", "/incomplete", "/blank", "/nul", "/long", "/unexpected"} {
		run, err := newModel(srv.URL+path, "fixture", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		model := "fixture"
		if path == "/unexpected" {
			model = "other"
		}
		if got, err := run(t.Context(), worker.Job{Model: model}); err == nil || got != (worker.Result{}) {
			t.Fatal(path, got, err)
		}
	}
}
