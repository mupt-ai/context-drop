package servermain

import (
	"net/http"
	"net/url"
	"strings"

	"contextdrop.dev/context-drop/internal/drop"
)

// Only the two original service hosts can reach the application during drain.
// In particular, wildcard DNS must not expose the API on arbitrary origins.
func redirectLegacyHosts(next http.Handler, retired bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.TrimSuffix(strings.ToLower((&url.URL{Host: r.Host}).Hostname()), ".")
		var origin string
		switch {
		case host == "console.contextdrop.dev", host == "app.contextdrop.dev", host == "console.cdrop.dev":
			origin = "https://app.cdrop.dev"
		case host == "docs.contextdrop.dev":
			origin = "https://docs.cdrop.dev"
		case host == "contextdrop.dev", host == "www.cdrop.dev", strings.HasSuffix(host, ".contextdrop.dev"):
			origin = "https://cdrop.dev"
		default:
			next.ServeHTTP(w, r)
			return
		}
		move := publicLink(r, origin)
		if !retired && (host == "contextdrop.dev" || host == "console.contextdrop.dev") {
			// Old download clients and installers may not follow redirects.
			if !move || r.URL.Path == "/install.sh" || strings.HasPrefix(r.URL.Path, "/d/") {
				next.ServeHTTP(w, r)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !move {
			w.WriteHeader(http.StatusGone)
			return
		}
		// A fragment never reaches us. Leave it out of Location so browsers inherit it.
		w.Header().Set("Location", origin+r.URL.RequestURI())
		w.WriteHeader(http.StatusFound)
	})
}

func publicLink(r *http.Request, origin string) bool {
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
	if origin == "https://docs.cdrop.dev" {
		// Mintlify pages use nested slugs. Never redirect an encoded separator or
		// traversal segment into another origin.
		if path != r.URL.EscapedPath() || strings.Contains(path, "//") {
			return false
		}
		section, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		switch section {
		case "", "index", "quickstart", "cli", "extensions", "slack", "linear", "github", "mods", "hires", "agent-api", "server":
		default:
			return false
		}
		for _, part := range strings.Split(path, "/") {
			if part == "." || part == ".." {
				return false
			}
		}
		return true
	}
	if origin == "https://app.cdrop.dev" {
		return path == "/" || path == "/new" || path == "/device" || path == "/approve"
	}
	return path == "/" || path == "/install.sh" || path == "/agents.md" || (strings.HasPrefix(path, "/d/") && drop.ValidID(path[3:]))
}
