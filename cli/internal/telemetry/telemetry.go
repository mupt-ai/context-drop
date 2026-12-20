// Package telemetry sends a hosted server's product events to PostHog and its errors to Sentry. Both
// are off unless the server's environment names them, so a self-hosted server sends nothing, and the
// cdrop CLI never links this package.
//
// Nothing here takes a payload as given: callers hand over an allowlisted event name with a few
// enumerated properties, or an error that is reduced to its type, a scrubbed message, and code
// locations. People and orgs use keyed hashes except for the hosted console’s optional signup
// email, sent with a one-time ID. No request address goes out, so
// PostHog's geolocation is turned off too. Everything is sent from the server, so the console loads
// no third-party script and its content policy stays as strict as it is.
package telemetry

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultPostHogHost is PostHog's US cloud.
const DefaultPostHogHost = "https://us.i.posthog.com"

const (
	queueSize   = 256
	sendTimeout = 5 * time.Second
	// The server's own errors and the console's each have a budget a minute, so a flood of either
	// can't crowd out the other.
	serverErrorsPerMinute  = 30
	consoleErrorsPerMinute = 10
)

// Config names where events and errors go. With neither a PostHog key nor a Sentry DSN, New returns
// a nil Client, which sends nothing.
type Config struct {
	PostHogKey  string
	PostHogHost string // default DefaultPostHogHost
	SentryDSN   string
	Environment string // Sentry's environment (default production)
	Release     string // Sentry's release, such as the Cloud Run revision
	// Salt keys the hashes that stand for people and orgs, and analytics needs one. Keep it secret
	// and stable: a new salt makes everyone new.
	Salt string
	HTTP *http.Client
	// Log takes the client's own failures, at warning level, which is never reported.
	Log *slog.Logger
}

// Client sends events and errors in the background. A nil Client is valid and sends nothing.
type Client struct {
	cfg     Config
	capture string // PostHog's capture endpoint
	sentry  *dsn
	salt    []byte
	http    *http.Client
	log     *slog.Logger

	mu      sync.Mutex
	closed  bool
	queue   chan request
	done    chan struct{}
	server  budget
	console budget
}

// budget counts reports in the current minute.
type budget struct {
	window time.Time
	n, max int
}

type request struct {
	url    string
	header http.Header
	body   []byte
}

// New makes a client from cfg, or nil when cfg turns nothing on.
func New(cfg Config) (*Client, error) {
	cfg.PostHogKey, cfg.SentryDSN = strings.TrimSpace(cfg.PostHogKey), strings.TrimSpace(cfg.SentryDSN)
	if cfg.PostHogKey == "" && cfg.SentryDSN == "" {
		return nil, nil
	}
	c := &Client{cfg: cfg, http: cfg.HTTP, log: cfg.Log, queue: make(chan request, queueSize), done: make(chan struct{}),
		server: budget{max: serverErrorsPerMinute}, console: budget{max: consoleErrorsPerMinute}}
	if c.http == nil {
		c.http = &http.Client{Timeout: sendTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	if c.cfg.Environment == "" {
		c.cfg.Environment = "production"
	}
	if cfg.PostHogKey != "" {
		if cfg.Salt == "" {
			// Without a secret of the server's own, an ID's hash could be matched by hashing guesses.
			return nil, fmt.Errorf("CONTEXT_DROP_POSTHOG_KEY needs CONTEXT_DROP_TOKEN_KEY, the secret the IDs it sends are hashed with")
		}
		host := strings.TrimRight(strings.TrimSpace(cfg.PostHogHost), "/")
		if host == "" {
			host = DefaultPostHogHost
		}
		u, err := url.Parse(host)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return nil, fmt.Errorf("CONTEXT_DROP_POSTHOG_HOST must be a URL like %s", DefaultPostHogHost)
		}
		c.capture = host + "/i/v0/e/"
	}
	if cfg.SentryDSN != "" {
		d, err := parseDSN(cfg.SentryDSN)
		if err != nil {
			return nil, err
		}
		c.sentry = d
	}
	sum := sha256.Sum256([]byte("context-drop-telemetry:" + cfg.Salt))
	c.salt = sum[:]
	go c.run()
	return c, nil
}

// Analytics reports whether product events are sent.
func (c *Client) Analytics() bool { return c != nil && c.capture != "" }

// Errors reports whether errors are sent.
func (c *Client) Errors() bool { return c != nil && c.sentry != nil }

// Pseudonym is what kind's id is called in events: a keyed hash that can't be turned back into the
// ID, and is the same every time.
func (c *Client) Pseudonym(kind, id string) string {
	if c == nil || id == "" {
		return ""
	}
	m := hmac.New(sha256.New, c.salt)
	m.Write([]byte(kind + "\x00" + id))
	return kind + "_" + hex.EncodeToString(m.Sum(nil)[:16])
}

// enqueue sends a request in the background, or drops it when the queue is full or closed: telemetry
// never slows or stops what it watches.
func (c *Client) enqueue(r request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.queue <- r:
	default:
	}
}

// allowError counts one more error against its budget for the minute, so a loop of failures can't
// flood Sentry: the console's against the console's, the server's against the server's.
func (c *Client) allowError(console bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := &c.server
	if console {
		b = &c.console
	}
	now := time.Now()
	if now.Sub(b.window) > time.Minute {
		b.window, b.n = now, 0
	}
	if b.n >= b.max {
		return false
	}
	b.n++
	return true
}

func (c *Client) run() {
	defer close(c.done)
	for r := range c.queue {
		c.send(r)
	}
}

func (c *Client) send(r request) {
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(r.body))
	if err != nil {
		return
	}
	for k, v := range r.header {
		req.Header[k] = v
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Do not log transport errors or response bodies that could echo payload data.
		c.log.Warn("telemetry not sent", "host", req.URL.Host)
		return
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		c.log.Warn("telemetry not sent", "host", req.URL.Host, "status", resp.StatusCode)
	}
}

// Close sends what is queued, until ctx ends, and stops the client.
func (c *Client) Close(ctx context.Context) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.queue)
	}
	c.mu.Unlock()
	select {
	case <-c.done:
	case <-ctx.Done():
	}
}
