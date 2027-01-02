// Package home serves the public website independently of any organization.
package home

import (
	"bytes"
	"embed"
	"io/fs"
	"net/http"
	"strings"
	"time"
)

//go:embed web
var web embed.FS

func Serve(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	switch {
	case path == "/" || path == "/index.html":
		path = "/home/index.html"
	case strings.HasPrefix(path, "/shared/"), strings.HasPrefix(path, "/home/"):
	default:
		return false
	}
	name := "web" + path
	if !fs.ValidPath(name) {
		http.NotFound(w, r)
		return true
	}
	data, err := web.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return true
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	return true
}
