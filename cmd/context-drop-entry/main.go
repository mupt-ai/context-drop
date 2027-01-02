package main

import (
	"contextdrop.dev/context-drop/mods/home"
	"log"
	"net/http"
	"strings"
	"time"
)

const origin = "https://app.cdrop.dev"

func entry(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Link", "<"+origin+">; rel=\"alternate\"")
	// Never forward requests, tokens, legacy links, payloads or callback parameters across origins.
	path := r.URL.Path
	host, _, _ := strings.Cut(strings.ToLower(r.Host), ":")
	// The app is served directly by the authenticated backend, never by this site.
	if host == "app.cdrop.dev" {
		http.Error(w, "App host misrouted", http.StatusMisdirectedRequest)
		return
	}
	if r.Method == "GET" || r.Method == "HEAD" {
		switch {
		case host == "console.contextdrop.dev" || path == "/console" || strings.HasPrefix(path, "/console/") || path == "/login" || path == "/app" || strings.HasPrefix(path, "/app/"):
			h.Set("Location", origin+"/")
			w.WriteHeader(http.StatusFound)
			return
		case host == "contextdrop.dev" || host == "www.contextdrop.dev" || host == "www.cdrop.dev":
			h.Set("Location", "https://cdrop.dev"+r.URL.EscapedPath())
			w.WriteHeader(http.StatusMovedPermanently)
			return
		case home.Serve(w, r):
			return
		}
	}
	h.Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusGone)
	_, _ = w.Write([]byte(`{"error":"legacy_endpoint_retired","server":"` + origin + `","action":"Use the native CLI and enroll again on your organization's server."}`))
}
func main() {
	s := &http.Server{Addr: ":8080", Handler: http.HandlerFunc(entry), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
	log.Fatal(s.ListenAndServe())
}
