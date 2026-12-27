package servermain

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRetireLegacyHosts(t *testing.T) {
	handler := redirectLegacyHosts(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }), true)
	for _, tc := range []struct {
		method, host, path, header string
		status                     int
		location                   string
	}{
		{"GET", "contextdrop.dev", "/?from=a%2Fb&from=c", "", 302, "https://cdrop.dev/?from=a%2Fb&from=c"},
		{"HEAD", "WWW.ContextDrop.dev:443", "/install.sh", "", 302, "https://cdrop.dev/install.sh"},
		{"GET", "contextdrop.dev", "/agents.md", "", 302, "https://cdrop.dev/agents.md"},
		{"GET", "www.cdrop.dev", "/d/abcdefghijklmnop", "", 302, "https://cdrop.dev/d/abcdefghijklmnop"},
		{"GET", "console.contextdrop.dev", "/new?org=lab", "", 302, "https://app.cdrop.dev/new?org=lab"},
		{"GET", "console.cdrop.dev", "/", "", 302, "https://app.cdrop.dev/"},
		{"GET", "app.cdrop.dev", "/new?org=lab", "", 204, ""},
		{"GET", "app.cdrop.dev", "/auth/google/callback?code=x", "", 204, ""},
		{"GET", "cdrop.dev", "/", "", 204, ""},
		{"GET", "contextdrop.dev.invalid", "/", "", 204, ""},
		{"GET", "contextdrop.dev", "//evil.test", "", 410, ""},
		{"GET", "contextdrop.dev", "/%2Fevil.test", "", 410, ""},
		{"GET", "contextdrop.dev", "/?%74oken=x", "", 410, ""},
		{"GET", "contextdrop.dev", "/", "Authorization", 410, ""},
		{"GET", "contextdrop.dev", "/", "Upgrade", 410, ""},
		{"POST", "contextdrop.dev", "/", "", 410, ""},
		{"GET", "contextdrop.dev", "/v1/lab/connect", "Upgrade", 410, ""},
		{"POST", "contextdrop.dev", "/v1/drops", "", 410, ""},
		{"GET", "console.contextdrop.dev", "/auth/github/callback?code=x", "", 410, ""},
		{"POST", "contextdrop.dev", "/v1/tracker/events", "", 410, ""},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Host = tc.host
		r.Header.Set("X-Forwarded-Host", "evil.test")
		if tc.header != "" {
			r.Header.Set(tc.header, "synthetic")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		t.Logf("%s %s%s  %d %s", tc.method, tc.host, tc.path, w.Code, w.Header().Get("Location"))
		if w.Code != tc.status || w.Header().Get("Location") != tc.location {
			t.Errorf("want %d %s", tc.status, tc.location)
		}
	}
}

func TestRedirectDuringDrain(t *testing.T) {
	handler := redirectLegacyHosts(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }), false)
	for _, tc := range []struct {
		host, path string
		status     int
		location   string
	}{
		{"contextdrop.dev", "/?ref=a%2Fb", 302, "https://cdrop.dev/?ref=a%2Fb"},
		{"console.contextdrop.dev", "/new?org=a", 302, "https://app.cdrop.dev/new?org=a"},
		{"APP.contextdrop.dev.:443", "/", 302, "https://app.cdrop.dev/"},
		{"other.contextdrop.dev", "/", 302, "https://cdrop.dev/"},
		{"notcontextdrop.dev", "/", 204, ""},
		{"docs.contextdrop.dev", "/mods/example?ref=abc", 302, "https://docs.cdrop.dev/mods/example?ref=abc"},
		{"docs.contextdrop.dev", "/mods/%2e%2e/b", 410, ""},
		{"docs.contextdrop.dev", "//example.org", 410, ""},
		{"docs.contextdrop.dev", "/?token=x", 410, ""},
		{"docs.cdrop.dev", "/", 204, ""},
		{"docs.contextdrop.dev", "/join/secret", 410, ""},
		{"docs.contextdrop.dev", "/mods/../server", 410, ""},
		{"contextdrop.dev", "/health", 204, ""},
		{"contextdrop.dev", "/install.sh", 204, ""},
		{"contextdrop.dev", "/d/abcdefghijklmnop", 204, ""},
		{"contextdrop.dev", "/v1/org/connect", 204, ""},
		{"other.contextdrop.dev", "/v1/org/connect", 410, ""},
		{"console.contextdrop.dev", "/auth/google/callback?code=x", 204, ""},
		{"console.contextdrop.dev", "/join/secret", 204, ""},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Host = tc.host
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.status || w.Header().Get("Location") != tc.location {
			t.Errorf("%s%s: got %d %q", tc.host, tc.path, w.Code, w.Header().Get("Location"))
		}
	}
}
