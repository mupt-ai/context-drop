package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPublicEntry(t *testing.T) {
	for _, tc := range []struct {
		url    string
		status int
	}{{"contextdrop.dev/", 200}, {"www.cdrop.dev/", 200}, {"contextdrop.dev/shared/copy.js", 200}, {"contextdrop.dev/home/home.css", 200}, {"console.contextdrop.dev/", 421}, {"console.contextdrop.dev/console/", 421}, {"app.cdrop.dev/", 302}, {"contextdrop.dev/console/?private=test", 302}, {"contextdrop.dev/v1/messages", 410}} {
		w := httptest.NewRecorder()
		entry(w, httptest.NewRequest("GET", "https://"+tc.url, nil))
		if w.Code != tc.status || tc.status == 302 && w.Header().Get("Location") != "https://console.contextdrop.dev/console/" {
			t.Fatal(tc.url, w.Code)
		}
		if tc.url == "contextdrop.dev/" && (!strings.Contains(w.Body.String(), "Let Your Agents") || strings.Contains(w.Body.String(), "{{") || strings.Contains(w.Body.String(), ".native.contextdrop.dev") || !strings.Contains(w.Body.String(), `href="https://console.contextdrop.dev/"`)) {
			t.Fatal("missing or unresolved homepage")
		}
	}
}
