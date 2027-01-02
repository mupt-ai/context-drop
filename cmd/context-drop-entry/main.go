package main

import (
	"contextdrop.dev/context-drop/mods/home"
	"log"
	"net/http"
	"strings"
	"time"
)

const origin = "https://console.contextdrop.dev"

func entry(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Link", "<"+origin+">; rel=\"alternate\"")
	// Never forward requests, tokens, legacy links, payloads or callback parameters across origins.
	path := r.URL.Path
	host, _, _ := strings.Cut(strings.ToLower(r.Host), ":")
	// The public console is served by the auth host, not this marketing service.
	if host == "console.contextdrop.dev" {
		http.Error(w, "Console host misrouted", http.StatusMisdirectedRequest)
		return
	}
	if (r.Method == "GET" || r.Method == "HEAD") && host != "app.cdrop.dev" && home.Serve(w, r) {
		return
	}
	if (r.Method == "GET" || r.Method == "HEAD") && (path == "/" || path == "/console" || strings.HasPrefix(path, "/console/") || path == "/login" || path == "/app" || strings.HasPrefix(path, "/app/") || path == "/index.html") {
		h.Set("Location", origin+"/console/")
		w.WriteHeader(302)
		return
	}
	h.Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusGone)
	_, _ = w.Write([]byte(`{"error":"legacy_endpoint_retired","server":"` + origin + `","action":"Use the native CLI and enroll again on your organization's server."}`))
}
func main() {
	s := &http.Server{Addr: ":8080", Handler: http.HandlerFunc(entry), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
	log.Fatal(s.ListenAndServe())
}
