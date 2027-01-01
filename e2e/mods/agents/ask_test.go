package agents_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func askServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	prev := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = prev })
	t.Setenv("CDROP_ASK_URL", server.URL+"/chat/completions")
	t.Setenv("CDROP_ASK_MODEL", "test-model")
	t.Setenv("CDROP_ASK_API_KEY", "test-provider-key")
	return server.URL
}
