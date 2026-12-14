// Package devin is a small client for Devin's v3 REST API (https://docs.devin.ai/api-reference): it
// creates sessions on Devin's cloud, reads their messages and status, sends them messages, and ends them.
// See docs/design/devin-cloud-sessions.md.
package devin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is Devin's API.
const DefaultBaseURL = "https://api.devin.ai"

// Credentials reach one Devin org: a service user's API key or a person's PAT (both cog_...), and the org.
type Credentials struct {
	OrgID  string `json:"org_id"`
	APIKey string `json:"api_key"`
	// BaseURL is Devin's API; empty for DefaultBaseURL. Tests point it elsewhere.
	BaseURL string `json:"base_url,omitempty"`
}

// CredentialsFile is where `cdrop devin login` keeps the credentials, under Context Drop's home.
func CredentialsFile(home string) string { return filepath.Join(home, "devin.json") }

// ErrNoCredentials reports that no Devin key is set up here.
var ErrNoCredentials = errors.New("no way to reach Devin: sign in with the Devin CLI (`devin auth login`), or run `cdrop devin login --org ORG_ID`, or set DEVIN_API_KEY and DEVIN_ORG_ID")

// LoadCredentials reads DEVIN_API_KEY and DEVIN_ORG_ID (and DEVIN_API_URL), which win over the file
// `cdrop devin login` writes under home.
func LoadCredentials(home string, getenv func(string) string) (Credentials, error) {
	var c Credentials
	data, err := os.ReadFile(CredentialsFile(home))
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &c); err != nil {
			return Credentials{}, fmt.Errorf("read %s: %w", CredentialsFile(home), err)
		}
	case !os.IsNotExist(err):
		return Credentials{}, err
	}
	if getenv != nil {
		for key, dst := range map[string]*string{"DEVIN_API_KEY": &c.APIKey, "DEVIN_ORG_ID": &c.OrgID, "DEVIN_API_URL": &c.BaseURL} {
			if v := strings.TrimSpace(getenv(key)); v != "" {
				*dst = v
			}
		}
	}
	c.APIKey, c.OrgID = strings.TrimSpace(c.APIKey), strings.TrimSpace(c.OrgID)
	if c.APIKey == "" || c.OrgID == "" {
		return Credentials{}, ErrNoCredentials
	}
	return c, nil
}

// SaveCredentials writes c where LoadCredentials finds it, readable by this user only.
func SaveCredentials(home string, c Credentials) error {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	path := CredentialsFile(home)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Client calls one Devin org.
type Client struct {
	Credentials
	HTTP *http.Client
}

// New returns a client for c.
func New(c Credentials) *Client {
	return &Client{Credentials: c, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// Session is the part of Devin's SessionResponse Context Drop uses.
type Session struct {
	ID           string   `json:"session_id"`
	URL          string   `json:"url"`
	Status       string   `json:"status"`
	StatusDetail string   `json:"status_detail"`
	Title        string   `json:"title"`
	OrgID        string   `json:"org_id"`
	Tags         []string `json:"tags"`
	CreatedAt    int64    `json:"created_at"`
	UpdatedAt    int64    `json:"updated_at"`
	IsArchived   bool     `json:"is_archived"`
	ACUs         float64  `json:"acus_consumed"`
	PullRequests []struct {
		URL   string `json:"pr_url"`
		State string `json:"pr_state"`
	} `json:"pull_requests"`
}

// Session statuses and details, as Devin's API names them.
const (
	StatusNew       = "new"
	StatusClaimed   = "claimed"
	StatusRunning   = "running"
	StatusExit      = "exit"
	StatusError     = "error"
	StatusSuspended = "suspended"
	StatusResuming  = "resuming"

	DetailWorking            = "working"
	DetailWaitingForUser     = "waiting_for_user"
	DetailWaitingForApproval = "waiting_for_approval"
	DetailFinished           = "finished"
)

// Ended reports whether the session will do nothing more: it exited, failed, or was archived.
func (s Session) Ended() bool {
	return s.Status == StatusExit || s.Status == StatusError || s.IsArchived
}

// Message is one message of a session: Source is "user" or "devin".
type Message struct {
	EventID   string `json:"event_id"`
	Source    string `json:"source"`
	Text      string `json:"message"`
	CreatedAt int64  `json:"created_at"`
	Username  string `json:"username"`
}

// Time converts one of Devin's integer timestamps. The API does not say its unit: a value too large to be
// seconds is taken as milliseconds.
func Time(v int64) time.Time {
	switch {
	case v <= 0:
		return time.Time{}
	case v > 1e12:
		return time.UnixMilli(v)
	}
	return time.Unix(v, 0)
}

// CreateRequest starts a session. Prompt is required.
type CreateRequest struct {
	Prompt      string   `json:"prompt"`
	Title       string   `json:"title,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Repos       []string `json:"repos,omitempty"`
	MaxACULimit int      `json:"max_acu_limit,omitempty"`
}

// APIError is an answer other than 2xx. It holds the start of the body, never the request's key.
type APIError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *APIError) Error() string {
	hint := ""
	switch e.Status {
	case http.StatusUnauthorized:
		hint = " (the key is wrong, expired, or a legacy apk_ key)"
	case http.StatusForbidden:
		hint = " (the key's role lacks the permission, or the org ID is not one it reaches)"
	case http.StatusTooManyRequests:
		hint = " (rate limited)"
	}
	return fmt.Sprintf("devin %s %s: %d%s: %s", e.Method, e.Path, e.Status, hint, e.Body)
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	full := "/v3/organizations/" + url.PathEscape(c.OrgID) + path
	req, err := http.NewRequestWithContext(ctx, method, base+full, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	httpc := c.HTTP
	if httpc == nil {
		httpc = http.DefaultClient
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return fmt.Errorf("devin %s %s: %w", method, full, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		text := strings.Join(strings.Fields(string(data)), " ")
		if len(text) > 300 {
			text = text[:300] + "…"
		}
		return &APIError{Method: method, Path: full, Status: resp.StatusCode, Body: text}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("devin %s %s: unexpected response: %w", method, full, err)
	}
	return nil
}

// Create starts a session with a prompt.
func (c *Client) Create(ctx context.Context, req CreateRequest) (Session, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return Session{}, fmt.Errorf("a Devin session starts with a prompt")
	}
	var s Session
	err := c.do(ctx, http.MethodPost, "/sessions", req, &s)
	return s, err
}

// Get reads a session's status.
func (c *Client) Get(ctx context.Context, id string) (Session, error) {
	var s Session
	err := c.do(ctx, http.MethodGet, "/sessions/"+url.PathEscape(id), nil, &s)
	return s, err
}

// Check makes the cheapest call that needs the key and the org: one page of one session.
func (c *Client) Check(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/sessions?first=1", nil, nil)
}

// maxMessagePages bounds Messages: 200 a page.
const maxMessagePages = 50

// Messages reads every message of a session, oldest first.
func (c *Client) Messages(ctx context.Context, id string) ([]Message, error) {
	var all []Message
	after := ""
	for range maxMessagePages {
		q := url.Values{"first": {"200"}}
		if after != "" {
			q.Set("after", after)
		}
		var page struct {
			Items       []Message `json:"items"`
			EndCursor   string    `json:"end_cursor"`
			HasNextPage bool      `json:"has_next_page"`
		}
		if err := c.do(ctx, http.MethodGet, "/sessions/"+url.PathEscape(id)+"/messages?"+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if !page.HasNextPage || page.EndCursor == "" || page.EndCursor == after {
			break
		}
		after = page.EndCursor
	}
	return all, nil
}

// Send gives a session a message. Devin resumes a suspended session for it.
func (c *Client) Send(ctx context.Context, id, text string) error {
	return c.do(ctx, http.MethodPost, "/sessions/"+url.PathEscape(id)+"/messages", map[string]string{"message": text}, nil)
}

// Terminate ends a session.
func (c *Client) Terminate(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/sessions/"+url.PathEscape(id), nil, nil)
}

// Backend is how Context Drop reaches Devin: the REST API with a key (Client), or the local Devin CLI's
// ACP relay with the login the CLI already holds (CLI).
type Backend interface {
	// Create starts a session with a prompt.
	Create(ctx context.Context, req CreateRequest) (Session, error)
	// Statuses reads the sessions with these IDs. A session Devin no longer has is left out; one it could not
	// read has its Err set.
	Statuses(ctx context.Context, ids []string) (map[string]Lookup, error)
	// Messages reads a session's messages, oldest first.
	Messages(ctx context.Context, id string) ([]Message, error)
	// Send gives a session a message.
	Send(ctx context.Context, id, text string) error
	// Stop ends the session as far as this transport can, and says what it did.
	Stop(ctx context.Context, id string) (string, error)
}

// Lookup is one session read by Statuses.
type Lookup struct {
	Session Session
	Err     error
}

var _ Backend = (*Client)(nil)

// Statuses reads each session with its own request, a few at a time.
func (c *Client) Statuses(ctx context.Context, ids []string) (map[string]Lookup, error) {
	var mu sync.Mutex
	out := map[string]Lookup{}
	var wg sync.WaitGroup
	limit := make(chan struct{}, 8)
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			limit <- struct{}{}
			defer func() { <-limit }()
			s, err := c.Get(ctx, id)
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
				return
			}
			mu.Lock()
			out[id] = Lookup{Session: s, Err: err}
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out, nil
}

// Stop terminates the session on Devin.
func (c *Client) Stop(ctx context.Context, id string) (string, error) {
	err := c.Terminate(ctx, id)
	var apiErr *APIError
	if err != nil && !(errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound) {
		return "", err
	}
	return "terminated Devin session " + id, nil
}
