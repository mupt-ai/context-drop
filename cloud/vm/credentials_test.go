package cloudvm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScopedCredentials(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var scope map[string]string
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer synthetic" || json.NewDecoder(r.Body).Decode(&scope) != nil || scope["org"] != "o" || scope["user"] != "u" {
			t.Error("missing auth or scope")
		}
		switch scope["repo"] {
		case "org/repo", "":
			w.Write([]byte(`{"github":"fake"}`))
		case "redirect":
			http.Redirect(w, r, "/private", 307)
		default:
			http.Error(w, "sensitive", 403)
		}
	}))
	defer s.Close()
	t.Setenv("CDROP_CLOUD_CREDENTIALS_URL", s.URL)
	t.Setenv("CDROP_CLOUD_CREDENTIALS_TOKEN", "synthetic")
	for _, repo := range []string{"org/repo", "", "redirect", "denied"} {
		grant, err := credentials(t.Context(), s.Client(), "o", "u", repo)
		if repo == "org/repo" {
			if err != nil || grant["github"] != "fake" {
				t.Fatal("missing grant")
			}
		} else if err == nil || strings.Contains(err.Error(), "sensitive") {
			t.Fatal("unsafe failure")
		}
	}
}
