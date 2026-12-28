package telemetry

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// dsn is a Sentry project's address: where its envelopes go, and the public key they carry.
type dsn struct {
	envelope string
	key      string
}

func parseDSN(s string) (*dsn, error) {
	u, err := url.Parse(s)
	bad := fmt.Errorf("CONTEXT_DROP_SENTRY_DSN must be a Sentry DSN like https://KEY@HOST/PROJECT")
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User == nil || u.User.Username() == "" {
		return nil, bad
	}
	path := strings.Trim(u.Path, "/")
	i := strings.LastIndex(path, "/")
	prefix, project := "", path
	if i >= 0 {
		prefix, project = path[:i+1], path[i+1:]
	}
	if project == "" {
		return nil, bad
	}
	if prefix != "" {
		prefix = "/" + prefix
	} else {
		prefix = "/"
	}
	return &dsn{envelope: u.Scheme + "://" + u.Host + prefix + "api/" + project + "/envelope/", key: u.User.Username()}, nil
}

// Frame is one call in an error's stack, from code alone: a function, a file and a line.
type Frame struct {
	Function string `json:"function,omitempty"`
	File     string `json:"filename,omitempty"`
	Line     int    `json:"lineno,omitempty"`
	Col      int    `json:"colno,omitempty"`
	InApp    bool   `json:"in_app"`
}

// Exception is an error as Sentry gets it. Value is scrubbed again before it is sent.
type Exception struct {
	Platform  string // go or javascript
	Logger    string // what reported it: slog, panic, console
	Type      string
	Value     string
	Mechanism string
	Handled   bool
	Frames    []Frame // the innermost call first
	Tags      map[string]string
}

// Report sends an error to Sentry, a few a minute at most.
func (c *Client) Report(e Exception) {
	if !c.Errors() || !c.allowError(e.Platform == "javascript") {
		return
	}
	frames := make([]Frame, 0, len(e.Frames))
	for i := len(e.Frames) - 1; i >= 0; i-- { // Sentry lists the outermost call first
		frames = append(frames, e.Frames[i])
	}
	ex := map[string]any{
		"type":      truncate(e.Type, 120),
		"value":     Scrub(e.Value),
		"mechanism": map[string]any{"type": e.Mechanism, "handled": e.Handled},
	}
	if len(frames) > 0 {
		ex["stacktrace"] = map[string]any{"frames": frames}
	}
	tags := map[string]string{}
	for k, v := range e.Tags {
		tags[k] = truncate(v, 200)
	}
	id := eventID()
	event := map[string]any{
		"event_id":    id,
		"timestamp":   float64(time.Now().UnixMilli()) / 1000,
		"platform":    e.Platform,
		"level":       "error",
		"logger":      e.Logger,
		"environment": c.cfg.Environment,
		"exception":   map[string]any{"values": []any{ex}},
		"tags":        tags,
		"sdk":         map[string]string{"name": "context-drop.telemetry", "version": "1.0.0"},
	}
	if c.cfg.Release != "" {
		event["release"] = c.cfg.Release
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return
	}
	head, _ := json.Marshal(map[string]string{"event_id": id, "sent_at": time.Now().UTC().Format(time.RFC3339)})
	item, _ := json.Marshal(map[string]any{"type": "event", "length": len(payload), "content_type": "application/json"})
	body := append(append(append(append(head, '\n'), item...), '\n'), payload...)
	c.enqueue(request{url: c.sentry.envelope, header: http.Header{
		"Content-Type":  {"application/x-sentry-envelope"},
		"X-Sentry-Auth": {"Sentry sentry_version=7, sentry_client=context-drop.telemetry/1.0.0, sentry_key=" + c.sentry.key},
	}, body: body})
}

func eventID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
