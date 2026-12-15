// Package billing is this server's side of the billing service (the billing/ module at the top of the
// repository), for a server that bills orgs for the computers it pays for: persistent agents' computers
// on the server's own E2B account.
//
// Before a message that may use such a computer, Computers asks billing how much computer time the org
// has paid for this month, and holds the message's time on the managed ledger against it: an org with
// no subscription, or none left, is refused. Once the message ends, its time is settled at what the
// computer ran, and every minute what was settled is sent on to billing, which bills the org for it on
// Stripe. Each message's time goes under its hold's ID, so it is billed once however often it is sent.
package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls the billing service at URL, with the secret the two share.
type Client struct {
	URL, Token string
	HTTP       *http.Client
}

// Entitlement is what an org has paid for: whether it may use computers the server pays for, and how
// many seconds of them this billing period, from From until Until.
type Entitlement struct {
	Active         bool      `json:"active"`
	SandboxSeconds int64     `json:"sandbox_seconds"`
	From           time.Time `json:"from"`
	Until          time.Time `json:"until"`
}

// Refused is billing turning a request down for good (400, 409 or 422): sending it again changes nothing.
// Any other failure, such as a wrong address or secret, or billing being down, is tried again.
type Refused struct {
	Status  int
	Message string
}

func (e *Refused) Error() string {
	return fmt.Sprintf("billing refused it (%d): %s", e.Status, e.Message)
}

// stamp is how billing reads when an org was made.
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// Entitlement is what org, made at created, has paid for.
func (c *Client) Entitlement(ctx context.Context, org string, created time.Time) (Entitlement, error) {
	var e Entitlement
	err := c.call(ctx, http.MethodGet, "/v1/entitlements/"+url.PathEscape(org)+"?created="+url.QueryEscape(stamp(created)), nil, &e)
	return e, err
}

// Usage sends seconds of computer time org used, under id, at at. Sent again, it is counted once.
func (c *Client) Usage(ctx context.Context, org string, created time.Time, id string, seconds int64, at time.Time) error {
	return c.call(ctx, http.MethodPost, "/v1/usage", map[string]any{"org": org, "created": stamp(created), "id": id, "seconds": seconds, "at": at.UTC()}, nil)
}

// OrgDeleted tells billing org was deleted: it bills what the org used and ends its subscription.
func (c *Client) OrgDeleted(ctx context.Context, org string, created time.Time) error {
	return c.call(ctx, http.MethodPost, "/v1/orgs/deleted", map[string]any{"org": org, "created": stamp(created)}, nil)
}

func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		msg := e.Error.Message
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusUnprocessableEntity {
			return &Refused{Status: resp.StatusCode, Message: msg}
		}
		return fmt.Errorf("billing answered %d: %s", resp.StatusCode, msg)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errors.New("billing answered with something other than JSON")
	}
	return nil
}

// PrepaidComputer never goes through the Team ledger or its Stripe meter.
func (c *Client) PrepaidComputer(ctx context.Context, grant, action string, seconds *int64) error {
	return c.call(ctx, "POST", "/v1/inference/computer", map[string]any{"grant": grant, "action": action, "seconds": seconds}, nil)
}
