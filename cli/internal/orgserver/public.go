package orgserver

import (
	"net/http"

	"contextdrop.dev/context-drop/internal/extensions"
)

// PublicHandler serves what the internet may reach on a server that is otherwise private, such as one
// on a tailnet with only Funnel open: the routes extensions declare public (the webhooks Slack and
// Linear deliver, and the pictures Slack fetches), and nothing else. The console, the API, and every
// org's routes are not found here. Call it after Register: an extension that did not register adds
// nothing.
func (s *Server) PublicHandler() http.Handler {
	mux := http.NewServeMux()
	for _, e := range s.Extensions {
		if p, ok := e.(extensions.Publisher); ok {
			p.Public(mux)
		}
	}
	return mux
}
