package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Settings > Devin API > PATs. Both service keys and human tokens start
// with cog_, so account setup must check the principal and session org.
// Always specify the org because /self otherwise picks the first visible
// one. Sessions consume the account's quota or credits under its plan.
// https://docs.devin.ai/admin/billing
// https://docs.devin.ai/api-reference/personal-access-tokens
// https://docs.devin.ai/api-reference/v3/self/self
type devinCloud struct{ client *http.Client }

func newDevinCloud() cloudProvider {
	return &devinCloud{client: &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

var devinOrg = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var devinID = regexp.MustCompile(`^devin-[A-Za-z0-9_-]{1,128}$`)

func (d *devinCloud) request(ctx context.Context, a cloudAccount, method, path string, body, out any) error {
	if !devinOrg.MatchString(a.Organization) || !strings.HasPrefix(a.Token, "cog_") || len(a.Token) <= 4 {
		return errors.New("Devin requires an organization ID and personal access token")
	}
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil || buf.Len() > 1<<20 {
			return errors.New("invalid Devin request")
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.devin.ai/v3/"+path, &buf)
	if err != nil {
		return errors.New("invalid Devin request")
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	req.Header.Set("X-Cog-Org-Id", a.Organization)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Devin request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Devin returned HTTP %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	const limit = 4 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(b) > limit || json.Unmarshal(b, out) != nil {
		return errors.New("invalid Devin response")
	}
	return nil
}

func (d *devinCloud) Validate(ctx context.Context, a cloudAccount) error {
	var self struct {
		Principal string `json:"principal_type"`
		Org       string `json:"devin_sessions_org_id"`
	}
	if err := d.request(ctx, a, "GET", "self", nil, &self); err != nil {
		return err
	}
	if self.Principal != "pat_user" || self.Org != a.Organization {
		return errors.New("Devin requires a personal access token with session access in this organization")
	}
	return nil
}

func devinSessions(a cloudAccount) string { return "organizations/" + a.Organization + "/sessions" }

type devinSession struct {
	ID     string `json:"session_id"`
	Status string
	Detail string `json:"status_detail"`
	URL    string
}

func (s devinSession) session() (cloudSession, error) {
	if !devinID.MatchString(s.ID) || s.Status == "" {
		return cloudSession{}, errors.New("invalid Devin session")
	}
	link := "https://app.devin.ai/sessions/" + s.ID
	if s.URL == "https://app.devin.ai/sessions/"+strings.TrimPrefix(s.ID, "devin-") {
		link = s.URL
	}
	status := "blocked"
	switch {
	case s.Status == "error" || s.Detail == "error":
		status = "failed"
	case s.Detail == "finished":
		status = "completed"
	case s.Detail == "user_request":
		status = "stopped"
	case s.Detail == "waiting_for_user" || s.Detail == "inactivity":
		status = "idle"
	case s.Detail != "" && s.Detail != "working": // approval, usage limits or unknown
	case s.Status == "exit":
		status = "stopped"
	case s.Status == "suspended":
		status = "idle"
	case s.Status == "new" || s.Status == "claimed" || s.Status == "running" || s.Status == "resuming":
		status = "working"
	}
	return cloudSession{ID: s.ID, URL: link, Status: status}, nil
}

// https://docs.devin.ai/api-reference/v3/sessions/post-organizations-sessions
// Environment selects a platform or outpost pool. Devin documents branch
// hints in prompts only, and no create idempotency key. Never retry a POST.
func (d *devinCloud) Start(ctx context.Context, a cloudAccount, in cloudStart) (cloudSession, error) {
	if in.Ref != "" {
		return cloudSession{}, fmt.Errorf("Devin cannot pin a Git ref: %w", errCloudUnsupported)
	}
	body := map[string]any{"repos": []string{in.Repo}, "prompt": "Repo: " + in.Repo + "\n" + in.Prompt}
	if in.Name != "" {
		body["title"] = in.Name
	}
	if in.Environment != "" {
		body["platform"] = in.Environment
	}
	var s devinSession
	if err := d.request(ctx, a, "POST", devinSessions(a), body, &s); err != nil {
		return cloudSession{}, err
	}
	return s.session()
}

// https://docs.devin.ai/api-reference/v3/sessions/get-organizations-session-messages
func (d *devinCloud) Read(ctx context.Context, a cloudAccount, id string) (cloudSession, error) {
	if !devinID.MatchString(id) {
		return cloudSession{}, errors.New("invalid Devin session ID")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	path := devinSessions(a) + "/" + id
	var s devinSession
	if err := d.request(ctx, a, "GET", path, nil, &s); err != nil {
		return cloudSession{}, err
	}
	if s.ID != id {
		return cloudSession{}, errors.New("unexpected Devin session ID")
	}
	result, err := s.session()
	if err != nil {
		return cloudSession{}, err
	}
	var transcript strings.Builder
	cursor := ""
	for page := 0; page < 10; page++ {
		var messages struct {
			Items []struct{ Source, Message string }
			More  bool   `json:"has_next_page"`
			End   string `json:"end_cursor"`
		}
		query := "?first=200"
		if cursor != "" {
			query += "&after=" + url.QueryEscape(cursor)
		}
		if err := d.request(ctx, a, "GET", path+"/messages"+query, nil, &messages); err != nil {
			return cloudSession{}, err
		}
		if messages.Items == nil {
			return cloudSession{}, errors.New("invalid Devin messages")
		}
		for _, m := range messages.Items {
			if transcript.Len()+len(m.Message)+len(m.Source) > 4<<20 {
				return cloudSession{}, errors.New("Devin transcript too large")
			}
			fmt.Fprintf(&transcript, "%s: %s\n", m.Source, m.Message)
		}
		if !messages.More {
			result.Transcript = strings.ReplaceAll(transcript.String(), a.Token, "[redacted]")
			return result, nil
		}
		if messages.End == "" || messages.End == cursor || len(messages.End) > 4096 {
			return cloudSession{}, errors.New("invalid Devin cursor")
		}
		cursor = messages.End
	}
	return cloudSession{}, errors.New("Devin transcript too long")
}

// Sending can resume a suspended session.
// https://docs.devin.ai/api-reference/v3/sessions/post-organizations-sessions-messages
func (d *devinCloud) Send(ctx context.Context, a cloudAccount, id, message string) error {
	if !devinID.MatchString(id) {
		return errors.New("invalid Devin session ID")
	}
	return d.request(ctx, a, "POST", devinSessions(a)+"/"+id+"/messages", map[string]string{"message": message}, nil)
}

// https://docs.devin.ai/api-reference/v3/sessions/delete-organizations-sessions
func (d *devinCloud) Stop(ctx context.Context, a cloudAccount, id string) error {
	if !devinID.MatchString(id) {
		return errors.New("invalid Devin session ID")
	}
	return d.request(ctx, a, "DELETE", devinSessions(a)+"/"+id, nil, nil)
}
