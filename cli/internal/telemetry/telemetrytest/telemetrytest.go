// Package telemetrytest stands in for PostHog and Sentry in tests: one local HTTP server that takes
// what they would, keeps every body as it arrived, and decodes it as they would.
package telemetrytest

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Collector is the stand-in. Point a client's PostHog host at PostHogHost and its DSN at SentryDSN.
type Collector struct {
	*httptest.Server
	PostHogHost, SentryDSN string

	mu     sync.Mutex
	raw    []string
	events []map[string]any
	errors []map[string]any
	auth   []string
}

// New starts a collector, closed when the test ends.
func New(t *testing.T) *Collector {
	t.Helper()
	c := &Collector{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /i/v0/e/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var ev map[string]any
		if err := json.Unmarshal(body, &ev); err != nil {
			t.Errorf("PostHog got a body that is not JSON: %q", body)
		}
		c.mu.Lock()
		c.raw, c.events = append(c.raw, string(body)), append(c.events, ev)
		c.mu.Unlock()
	})
	mux.HandleFunc("POST /api/42/envelope/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// An envelope is a header line, then each item's header line and its payload.
		lines := bytes.SplitN(body, []byte("\n"), 3)
		var item struct {
			Type   string `json:"type"`
			Length int    `json:"length"`
		}
		var ev map[string]any
		if len(lines) != 3 || json.Unmarshal(lines[1], &item) != nil || item.Type != "event" || item.Length != len(lines[2]) ||
			json.Unmarshal(lines[2], &ev) != nil {
			t.Errorf("Sentry got an envelope it can't read: %q", body)
		}
		c.mu.Lock()
		c.raw, c.errors, c.auth = append(c.raw, string(body)), append(c.errors, ev), append(c.auth, r.Header.Get("X-Sentry-Auth"))
		c.mu.Unlock()
	})
	c.Server = httptest.NewServer(mux)
	t.Cleanup(c.Close)
	c.PostHogHost = c.URL
	c.SentryDSN = strings.Replace(c.URL, "://", "://publickey@", 1) + "/42"
	return c
}

// Events are the PostHog events taken, in order.
func (c *Collector) Events() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.events...)
}

// Errors are the Sentry events taken, in order, and the auth header each came with.
func (c *Collector) Errors() ([]map[string]any, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.errors...), append([]string(nil), c.auth...)
}

// Raw is every body taken, as it arrived.
func (c *Collector) Raw() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.raw, "\n")
}
