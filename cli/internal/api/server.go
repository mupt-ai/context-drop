package api

import (
	"net/http"
)

type Server struct {
	orgs OrgRoutes
}

// OrgRoutes adds the org endpoints (join, list, read, send, and the daemon
// connection) to the server's routes.
type OrgRoutes interface {
	Register(mux *http.ServeMux)
}

type Options struct {
	// Orgs, when set, serves the org endpoints beside the health check.
	Orgs OrgRoutes
}

func NewServer(opts Options) *Server {
	return &Server{orgs: opts.Orgs}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /health", s.handleHealth)
	if s.orgs != nil {
		s.orgs.Register(mux)
	}
	return SecureHeaders(mux)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte("ok\n"))
}

// SecureHeaders adds the headers every response from the server carries.
func SecureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}
