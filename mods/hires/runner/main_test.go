package runner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTemporaryRelayErrors(t *testing.T) {
	for _, code := range []string{"busy", "timeout", "internal", "canceled", "unavailable", "http503", "denied"} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/invoke" {
					t.Error("unexpected model call")
				}
				if calls.Add(1) > 1 {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				if code != "http503" {
					fmt.Fprintf(w, `{"op":"result","error":{"code":%q,"message":"private"}}`, code)
				}
			}))
			defer s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cfg := map[string]string{"HIRE_ID": "00000000-0000-0000-0000-000000000001", "SERVER_URL": s.URL, "HIRE_WORKER_KEY": "synthetic", "HIRE_MODEL_URL": s.URL + "/model", "HIRE_MODEL": "test"}
			err := Run(ctx, func(name string) string { return cfg[name] })
			if err == nil || strings.Contains(err.Error(), "private") {
				t.Fatal(err)
			}
			if code == "denied" {
				if calls.Load() != 1 || !strings.Contains(err.Error(), "rejected") {
					t.Fatal(calls.Load(), err)
				}
			} else if calls.Load() != 2 || !strings.Contains(err.Error(), "expired or revoked") {
				t.Fatal(calls.Load(), err)
			}
		})
	}
}
