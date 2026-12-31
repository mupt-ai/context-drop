// Package console serves the embedded browser client for one organization.
package console

import (
	_ "embed"
	"net/http"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/modkit"
)

const Path = "/console/"

//go:embed index.html
var page string

//go:embed console.css
var styles string

//go:embed console.js
var script string

// Mod exports only public static assets. The browser uses the server's
// same-origin session bridge to discover and invoke as the signed-in person.
func Mod() modkit.Definition { return ForProviders("github", "google") }

func ForProviders(names ...string) modkit.Definition {
	var html strings.Builder
	for line := range strings.SplitAfterSeq(page, "\n") {
		if strings.Contains(line, "/auth/github/start") && !slices.Contains(names, "github") || strings.Contains(line, "/auth/google/start") && !slices.Contains(names, "google") {
			continue
		}
		html.WriteString(line)
	}

	return modkit.Definition{
		Name: "console", Version: "1.0.0", Description: "Organization web console",
		Routes: []modkit.Route{
			asset("/", "text/html", html.String()),
			asset("/styles", "text/css", styles),
			asset("/app", "text/javascript", script),
		},
	}
}

func asset(path, contentType, body string) modkit.Route {
	return modkit.Route{Method: "GET", Path: path, Handler: func(_ modkit.Context, w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set("Content-Type", contentType+"; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		_, _ = w.Write([]byte(body))
	}}
}
