package orgserver

import (
	"bytes"
	"compress/gzip"
	"html"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	contextdrop "contextdrop.dev/context-drop"
	"contextdrop.dev/context-drop/cloud"
	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/web"
)

// handleHome serves the home page, with its links to this server's dashboard, its install command,
// which goes on to setup, and the prompt for a coding agent.
func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	page, err := web.Files.ReadFile("home/index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	webHeaders(w)
	// The home page alone reaches past this server: it reads the repository's star count from GitHub.
	w.Header().Set("Content-Security-Policy", contentPolicy("https://api.github.com"))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = strings.NewReplacer("{{console}}", html.EscapeString(s.ConsoleURL),
		"{{install}}", html.EscapeString(installCommand(s.origin(r))+" -s setup"+serverFlag(s.origin(r))),
		"{{prompt}}", html.EscapeString(agentPrompt(s.origin(r)))).
		WriteString(w, string(page))
}

// agentPrompt is what a person says to their coding agent to have it set cdrop up: the steps are at the link.
func agentPrompt(origin string) string {
	return "Set up cdrop for me. Read " + origin + "/agents.md and follow it."
}

// serverFlag is the flag that names a server to setup, or nothing for the one it uses anyway.
func serverFlag(origin string) string {
	if origin == agentapi.DefaultServer {
		return ""
	}
	return " --server " + origin
}

// handleAgentGuide serves the steps a coding agent follows to set cdrop up, with this server's commands.
func (s *Server) handleAgentGuide(w http.ResponseWriter, r *http.Request) {
	guide, err := web.Files.ReadFile("home/agents.md")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/markdown; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	_, _ = strings.NewReplacer("{{install}}", installCommand(s.origin(r)), "{{server}}", serverFlag(s.origin(r))).
		WriteString(w, string(guide))
}

// installCommand installs the CLI from a server's own copy of the installer.
func installCommand(origin string) string {
	return "curl -fsSL " + origin + "/install.sh | bash"
}

// handleInstallScript serves the installer itself, not a redirect to it, so curl without -L works. It
// is cached briefly: a fix to it should reach people soon after a deploy.
func handleInstallScript(w http.ResponseWriter, _ *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "public, max-age=300")
	h.Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(contextdrop.InstallScript)
}

// webHeaders keep the dashboard to its own files and out of frames and caches: it shows transcripts.
func webHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", contentPolicy())
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
}

// contentPolicy keeps a page to this server's own files, and its requests to this server and the
// origins named.
func contentPolicy(connect ...string) string {
	return "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src " +
		strings.Join(append([]string{"'self'"}, connect...), " ") +
		"; img-src 'self' data:; manifest-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}

// handleConsole serves the dashboard's page.
func (s *Server) handleConsole(w http.ResponseWriter, r *http.Request) {
	const name = "console/index.html"
	page, err := web.Files.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	webHeaders(w)
	if o := s.billingOrigin(); o != "" {
		// The console's billing page reads and changes the org's billing at the billing service.
		w.Header().Set("Content-Security-Policy", contentPolicy(o))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	writeWebFile(w, r, name, page)
}

// modHighlighter is the worker that colors a mod's source.
const modHighlighter = "console/mods/mod-highlight.js"

// pushWorker shows notifications, for every page of the console rather than its own folder.
const pushWorker = "console/push-worker.js"

// webTypes are the kinds of file the pages load.
var webTypes = map[string]string{
	".js":          "text/javascript; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".svg":         "image/svg+xml",
	".png":         "image/png",
	".woff2":       "font/woff2",
	".txt":         "text/plain; charset=utf-8",
	".webmanifest": "application/manifest+json",
}

// handleWebFile serves a file the pages load, at its path in the web folder. Pictures and fonts may be
// cached; scripts and styles are read again with each page, so they never lag behind it.
func handleWebFile(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	ext := path.Ext(name)
	data, err := web.Files.ReadFile(name)
	if name == "console/agents/cloud.css" || name == "console/agents/cloud.js" {
		data, err = cloud.Assets.ReadFile("console/" + path.Base(name))
	}
	if err != nil || webTypes[ext] == "" {
		http.NotFound(w, r)
		return
	}
	webHeaders(w)
	h := w.Header()
	h.Set("Content-Type", webTypes[ext])
	h.Set("X-Content-Type-Options", "nosniff")
	if name == modHighlighter {
		// Only the isolated TypeScript lexer needs WebAssembly, never the console page.
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'wasm-unsafe-eval'; frame-ancestors 'none'")
	}
	if name == pushWorker {
		h.Set("Service-Worker-Allowed", "/")
	}
	if ext != ".js" && ext != ".css" {
		h.Set("Cache-Control", "public, max-age=86400")
	}
	writeWebFile(w, r, name, data)
}

// gzippedWebFiles holds each embedded file compressed, by name, once it has been asked for.
var gzippedWebFiles sync.Map

// writeWebFile sends an embedded dashboard file, compressed for a browser that takes gzip. The files
// hold nothing of anyone's, so compressing them gives nothing away.
func writeWebFile(w http.ResponseWriter, r *http.Request, name string, data []byte) {
	w.Header().Add("Vary", "Accept-Encoding")
	if !takesGzip(r) {
		_, _ = w.Write(data)
		return
	}
	packed, ok := gzippedWebFiles.Load(name)
	if !ok {
		var b bytes.Buffer
		z, _ := gzip.NewWriterLevel(&b, gzip.BestCompression) // fails only for a level there is not
		_, _ = z.Write(data)
		_ = z.Close()
		packed, _ = gzippedWebFiles.LoadOrStore(name, b.Bytes())
	}
	w.Header().Set("Content-Encoding", "gzip")
	_, _ = w.Write(packed.([]byte))
}

// takesGzip reports whether the request's Accept-Encoding names gzip without refusing it.
func takesGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		coding, params, _ := strings.Cut(part, ";")
		if strings.TrimSpace(coding) == "gzip" {
			q, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(params), "q="), 64)
			return err != nil || q > 0
		}
	}
	return false
}
