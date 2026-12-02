package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestServerAnswersHealthChecks(t *testing.T) {
	h := NewServer(Options{}).Handler()
	for _, path := range []string{"/health", "/healthz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
			t.Fatalf("GET %s = %d %q", path, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("GET %s missing nosniff", path)
		}
	}
}
