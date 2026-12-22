package devin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"
)

// v3 organization endpoints only. Never follow a redirect carrying the key.
type client struct{ base, org, key string }

var httpClient = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var errAPI = errors.New("Devin did not confirm the request; check Devin before retrying")

func (c client) call(ctx context.Context, method, path string, body, out any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/v3/organizations/"+url.PathEscape(c.org)+"/sessions"+path, &buf)
	if err != nil {
		return errAPI
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	res, err := httpClient.Do(req)
	if err != nil {
		return errAPI
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound && path != "" {
		return errMissing
	}
	if res.StatusCode/100 != 2 {
		return errAPI
	}
	if out != nil && json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out) != nil {
		return errAPI
	}
	return nil
}

type session struct {
	ID       string `json:"session_id"`
	Status   string `json:"status"`
	Detail   string `json:"status_detail"`
	Archived bool   `json:"is_archived"`
}

func (s session) status() string {
	switch {
	case s.Archived || s.Status == "exit" || s.Status == "error":
		return "offline"
	case s.Detail == "waiting_for_approval":
		return "blocked"
	case s.Status == "suspended" || s.Status == "running" && (s.Detail == "waiting_for_user" || s.Detail == "finished"):
		return "idle"
	default:
		return "working"
	}
}

type message struct {
	Source  string `json:"source"`
	Text    string `json:"message"`
	Created int64  `json:"created_at"`
}

func (c client) messages(ctx context.Context, id string) ([]message, error) {
	var all []message
	after := ""
	for range 50 {
		q := url.Values{"first": {"200"}}
		if after != "" {
			q.Set("after", after)
		}
		var page struct {
			Items []message `json:"items"`
			End   string    `json:"end_cursor"`
			More  bool      `json:"has_next_page"`
		}
		if err := c.call(ctx, "GET", "/"+id+"/messages?"+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if !page.More {
			return all, nil
		}
		if page.End == "" || page.End == after {
			break
		}
		after = page.End
	}
	return nil, errors.New("could not read the complete Devin transcript")
}
