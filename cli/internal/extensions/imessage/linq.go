package imessage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultAPI is Linq's Partner API, version 3 (https://docs.linqapp.com/channel/imessage/).
const DefaultAPI = "https://api.linqapp.com/api/partner/v3"

// WebhookVersion is the payload version the extension's subscriptions ask for, so Linq cannot change
// the shape under it.
const WebhookVersion = "2026-02-03"

// MaxSkew is how far a webhook's timestamp may be from now: Linq's documented replay window.
const MaxSkew = 5 * time.Minute

// Client calls Linq's Partner API with an org's bearer token.
type Client struct {
	Token string
	// Base is the API's address; empty means Linq's.
	Base string
	HTTP *http.Client
}

// Error is a refusal from Linq.
type Error struct {
	Status int
	// Code is Linq's error code, such as 1007 (rate limited) or 2024 (the recipient opted out).
	Code int
	// RetryAfter is how long Linq said to wait, on a 429.
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("Linq answered %d (error %d)", e.Status, e.Code)
	}
	return fmt.Sprintf("Linq answered %d", e.Status)
}

// Retryable reports whether the same request may be sent again: Linq or the network failed.
func Retryable(err error) bool {
	var le *Error
	if errors.As(err, &le) {
		return le.Status >= 500
	}
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func (c Client) call(ctx context.Context, method, path string, body any, idem string, out any) error {
	base := c.Base
	if base == "" {
		base = DefaultAPI
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		// The URL can carry nothing secret, but say only what failed, not where.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("could not reach Linq: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		le := &Error{Status: resp.StatusCode}
		var e struct {
			Error struct {
				Code       int `json:"code"`
				RetryAfter int `json:"retry_after"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil {
			le.Code = e.Error.Code
			le.RetryAfter = time.Duration(e.Error.RetryAfter) * time.Second
		}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			le.RetryAfter = time.Duration(s) * time.Second
		}
		return le
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// PhoneNumber is a line on the Linq account.
type PhoneNumber struct {
	ID          string `json:"id"`
	PhoneNumber string `json:"phone_number"`
	LineType    string `json:"line_type"`
}

// PhoneNumbers lists the account's lines.
func (c Client) PhoneNumbers(ctx context.Context) ([]PhoneNumber, error) {
	var out struct {
		PhoneNumbers []PhoneNumber `json:"phone_numbers"`
	}
	err := c.call(ctx, http.MethodGet, "/phone_numbers", nil, "", &out)
	return out.PhoneNumbers, err
}

// Subscription is a webhook subscription; Secret is its signing secret, which Linq shows only when it
// makes one.
type Subscription struct {
	ID     string `json:"id"`
	Secret string `json:"signing_secret"`
}

// Subscribe has Linq post message.received for one line to target.
func (c Client) Subscribe(ctx context.Context, target, line string) (Subscription, error) {
	var out Subscription
	err := c.call(ctx, http.MethodPost, "/webhook-subscriptions", map[string]any{
		"target_url": target, "subscribed_events": []string{"message.received"}, "phone_numbers": []string{line},
	}, "", &out)
	if err == nil && (out.ID == "" || out.Secret == "") {
		err = errors.New("linq made a subscription without an ID or signing secret")
	}
	return out, err
}

// Unsubscribe deletes a webhook subscription.
func (c Client) Unsubscribe(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, "/webhook-subscriptions/"+url.PathEscape(id), nil, "", nil)
}

// Handle is someone in a chat. IsMe marks the org's own line.
type Handle struct {
	Handle string `json:"handle"`
	IsMe   bool   `json:"is_me"`
	// Status is active, left, or removed; Linq may leave it out.
	Status string `json:"status"`
}

// Chat is a conversation on a line.
type Chat struct {
	ID      string   `json:"id"`
	IsGroup bool     `json:"is_group"`
	Handles []Handle `json:"handles"`
}

// Chat reads a chat, with who is in it.
func (c Client) Chat(ctx context.Context, id string) (Chat, error) {
	var out Chat
	err := c.call(ctx, http.MethodGet, "/chats/"+url.PathEscape(id), nil, "", &out)
	return out, err
}

// Send posts text to a chat. key makes a retry of the same send safe: Linq sends it once.
func (c Client) Send(ctx context.Context, chat, text, key string) (messageID string, err error) {
	var out struct {
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
	}
	err = c.call(ctx, http.MethodPost, "/chats/"+url.PathEscape(chat)+"/messages", map[string]any{
		"message": map[string]any{"parts": []map[string]string{{"type": "text", "value": text}}},
	}, key, &out)
	return out.Message.ID, err
}

// ErrStale is a webhook signed too long ago, or too far ahead, to be taken: a replay.
var ErrStale = errors.New("stale")

// Verify checks a webhook against its subscription's signing secret, as Standard Webhooks signs it:
// an HMAC-SHA256 of "{webhook-id}.{webhook-timestamp}.{body}", sent as "v1,{base64}", and a timestamp
// within MaxSkew of now.
func Verify(secret string, h http.Header, body []byte, now time.Time) error {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil || len(key) == 0 {
		return errors.New("no usable signing secret")
	}
	id, ts, sigs := h.Get("webhook-id"), h.Get("webhook-timestamp"), h.Get("webhook-signature")
	if id == "" || ts == "" || sigs == "" {
		return errors.New("unsigned")
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return errors.New("bad timestamp")
	}
	if d := now.Sub(time.Unix(sec, 0)); d > MaxSkew || d < -MaxSkew {
		return ErrStale
	}
	want := sign(key, id, ts, body)
	for _, s := range strings.Fields(sigs) {
		if v, ok := strings.CutPrefix(s, "v1,"); ok && hmac.Equal([]byte(v), []byte(want)) {
			return nil
		}
	}
	return errors.New("bad signature")
}

func sign(key []byte, id, ts string, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + ts + "."))
	mac.Write(body)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// Sign makes the headers Verify accepts, for tests and fakes.
func Sign(secret, id string, at time.Time, body []byte) http.Header {
	key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	ts := strconv.FormatInt(at.Unix(), 10)
	h := http.Header{}
	h.Set("webhook-id", id)
	h.Set("webhook-timestamp", ts)
	h.Set("webhook-signature", "v1,"+sign(key, id, ts, body))
	return h
}
