package orgserver

import (
	"net/http"

	"contextdrop.dev/context-drop/internal/extensions"
)

// PublicHandler serves what the internet may reach on a server that is otherwise private, such as one
// on a tailnet with only Funnel open: the routes registered extensions declare public (in-process
// Publisher routes and remote extension webhooks whose manifest sets `public: true`), the machine
// photos shown beside agents at signed URLs, and nothing else. The console, the API, private
// webhooks, and every org's routes are not found here. Call it after Register.
func (s *Server) PublicHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(publicMachinePhotoRoute, s.handlePublicMachinePhoto)
	for _, b := range s.registry().Global() {
		if e := b.InProcess(); e != nil {
			if p, ok := e.(extensions.Publisher); ok {
				p.Public(mux)
			}
		}
	}
	// Remote extension webhooks are forwarded on Funnel only when the manifest marks them public: true.
	mux.HandleFunc("/ext/webhooks/global/{name}/{path...}", s.handleRemoteWebhook(true, true))
	mux.HandleFunc("/ext/webhooks/org/{org}/{name}/{path...}", s.handleRemoteWebhook(true, false))
	return mux
}
