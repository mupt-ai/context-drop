// Package console serves the embedded browser client for one organization.
package console

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/modkit"
)

const Path = "/console/"

//go:embed index.html
var page string

//go:embed web
var web embed.FS

// Mod exports only static resources. The browser uses the same-origin session
// bridge; the console provider has no permissions on organization data.
func Mod() modkit.Definition { return ForProviders("github", "google") }

func ForProviders(names ...string) modkit.Definition {
	var html strings.Builder
	for line := range strings.SplitAfterSeq(page, "\n") {
		if strings.Contains(line, "/auth/github/start") && !slices.Contains(names, "github") || strings.Contains(line, "/auth/google/start") && !slices.Contains(names, "google") {
			continue
		}
		html.WriteString(line)
	}
	routes := []modkit.Route{asset("/", "text/html; charset=utf-8", []byte(html.String())), asset("/app", "text/javascript", []byte(`import "./console/app.js";`))}
	types := map[string]string{".css": "text/css", ".js": "text/javascript", ".woff2": "font/woff2", ".svg": "image/svg+xml", ".png": "image/png", ".txt": "text/plain"}
	err := fs.WalkDir(web, "web", func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		kind := types[path.Ext(file)]
		if kind == "" {
			return nil
		}
		data, err := web.ReadFile(file)
		if err != nil {
			return err
		}
		route := strings.TrimPrefix(file, "web")
		if route == "/console/console.css" {
			route = "/styles"
		}
		routes = append(routes, asset(route, kind, data))
		return nil
	})
	if err != nil {
		panic(err)
	}
	return modkit.Definition{Name: "console", Version: "2.0.0", Description: "Organization web console", Routes: routes}
}

func asset(path, contentType string, body []byte) modkit.Route {
	return modkit.Route{Method: "GET", Path: path, Handler: func(_ modkit.Context, w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set("Content-Type", contentType)
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		_, _ = w.Write(body)
	}}
}
