package discord

import (
	"embed"
	"net/http"
)

//go:embed manage.html manage.js manage.css
var manager embed.FS

// Static shell only. Reads and mutations use signed-in, org-scoped Web routes.
func registerManager(mux *http.ServeMux) {
	for _, asset := range []struct{ path, file, content string }{
		{"/discord/manage", "manage.html", "text/html"},
		{"/discord/manage.js", "manage.js", "text/javascript"},
		{"/discord/manage.css", "manage.css", "text/css"},
	} {
		data, err := manager.ReadFile(asset.file)
		if err != nil {
			panic(err)
		}
		mux.HandleFunc("GET "+asset.path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", asset.content+"; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; font-src 'self'; connect-src 'self'; script-src 'self'; base-uri 'none'; frame-ancestors 'none'")
			_, _ = w.Write(data)
		})
	}
}
