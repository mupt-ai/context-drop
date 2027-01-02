package home

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPublicEntry(t *testing.T) {
	for _, tc := range []struct {
		method, url string
		status      int
		location    string
	}{
		{"GET", "cdrop.dev/", 200, ""}, {"GET", "cdrop.dev/shared/copy.js", 200, ""}, {"GET", "cdrop.dev/home/home.css", 200, ""},
		{"GET", "contextdrop.dev/", 301, "https://cdrop.dev/"}, {"GET", "www.contextdrop.dev/home/home.css?private=test", 301, "https://cdrop.dev/home/home.css"}, {"GET", "www.cdrop.dev/", 301, "https://cdrop.dev/"},
		{"GET", "console.contextdrop.dev/", 302, "https://app.cdrop.dev/"}, {"GET", "console.contextdrop.dev/auth/google/callback?code=test", 302, "https://app.cdrop.dev/"}, {"GET", "app.cdrop.dev/", 421, ""}, {"GET", "contextdrop.dev/console/?private=test", 302, "https://app.cdrop.dev/"}, {"POST", "contextdrop.dev/v1/messages", 410, ""}, {"GET", "cdrop.dev/v1/messages", 410, ""},
	} {
		w := httptest.NewRecorder()
		Entry(w, httptest.NewRequest(tc.method, "https://"+tc.url, nil))
		if w.Code != tc.status || w.Header().Get("Location") != tc.location {
			t.Fatal(tc.url, w.Code, w.Header().Get("Location"))
		}
		if tc.url == "cdrop.dev/" && (!strings.Contains(w.Body.String(), "Let Your Agents") || strings.Contains(w.Body.String(), "{{") || strings.Contains(w.Body.String(), "contextdrop.dev") || !strings.Contains(w.Body.String(), `href="https://app.cdrop.dev/"`)) {
			t.Fatal("missing or unresolved homepage")
		}
	}
}
