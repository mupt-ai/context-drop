package console_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/console"
)

func TestHostRoutes(t *testing.T) {
	relay := core.New(core.Config{Authorize: func(_ context.Context, subject core.Identity, access core.Access) bool {
		return subject.Provider && subject.ID == "console" && subject.Namespace == "fixture" &&
			access.Action == "http" && strings.HasPrefix(access.Name, "GET /console/")
	}})
	defer relay.Close()
	host := modkit.NewHost(relay, "fixture")
	defer host.Close()
	if err := host.Install(console.Mod()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path   string
		status         int
		mime, contains string
	}{
		{"GET", console.Path, 200, "text/html", "/console/app"},
		{"GET", "/console/styles", 200, "text/css", ".shell"},
		{"GET", "/console/app", 200, "text/javascript", "./console/app.js"},
		{"GET", "/console/console/app.js", 200, "text/javascript", "/discover"},
		{"GET", "/console/shared/fonts/geist.woff2", 200, "font/woff2", "wOF2"},
		{"GET", "/console/shared/dom.js", 200, "text/javascript", "export"},
		{"GET", "/console/other", 404, "", ""},
		{"POST", console.Path, 404, "", ""},
		{"GET", "/discover", 401, "", ""},
		{"POST", "/invoke", 401, "", ""},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Cookie", "cd_session=fixture-marker")
			w := httptest.NewRecorder()
			host.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d", w.Code, tc.status)
			}
			if tc.status != 200 {
				return
			}
			h := w.Header()
			if !strings.HasPrefix(h.Get("Content-Type"), tc.mime) || !strings.Contains(w.Body.String(), tc.contains) {
				t.Fatalf("wrong asset: %v", h)
			}
			if h.Get("Cache-Control") != "no-store" || !strings.Contains(h.Get("Content-Security-Policy"), "connect-src 'self'") {
				t.Fatalf("missing browser policy: %v", h)
			}
			if h.Get("Set-Cookie") != "" || strings.Contains(w.Body.String(), "fixture-marker") {
				t.Fatal("static route touched session")
			}
		})
	}
}
