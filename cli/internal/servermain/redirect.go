package servermain

import (
	"net/http"
	"net/url"
	"strings"

	"contextdrop.dev/context-drop/internal/drop"
)

// retireLegacyHosts runs before the mux can normalize paths or route credentials.
// A retired machine endpoint must never tell an HTTP client to replay a request.
func retireLegacyHosts(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower((&url.URL{Host: r.Host}).Hostname())
		var origin string
		switch strings.TrimSuffix(host, ".") {
		case "contextdrop.dev", "www.contextdrop.dev", "www.cdrop.dev":
			origin = "https://cdrop.dev"
		case "console.contextdrop.dev", "console.cdrop.dev":
			origin = "https://app.cdrop.dev"
		default:
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !publicLink(r, origin == "https://app.cdrop.dev") {
			w.WriteHeader(http.StatusGone)
			return
		}
		// A fragment never reaches us. Leave it out of Location so browsers inherit it.
		w.Header().Set("Location", origin+r.URL.RequestURI())
		w.WriteHeader(http.StatusFound)
	})
}

func publicLink(r *http.Request, console bool) bool {
	if (r.Method != "GET" && r.Method != "HEAD") || r.ContentLength != 0 || r.Header.Get("Authorization") != "" || r.Header.Get("Upgrade") != "" || r.Header.Get("X-API-Key") != "" || r.URL.Opaque != "" {
		return false
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || strings.Contains(r.URL.RawQuery, "#") {
		return false
	}
	for k := range q {
		switch strings.ToLower(k) {
		case "from", "ref", "org", "download", "utm_source", "utm_campaign", "utm_medium", "utm_content", "utm_term":
		default:
			return false
		}
	}
	path := r.URL.Path
	if console {
		return path == "/" || path == "/new" || path == "/device" || path == "/approve"
	}
	return path == "/" || path == "/install.sh" || (strings.HasPrefix(path, "/d/") && drop.ValidID(path[3:]))
}
