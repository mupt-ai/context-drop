package cloudvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"time"
)

// Credentials requests one grant for an authorized org member and repository.
// Only the broker receives the service token. Never forward its error bodies.
func Credentials(ctx context.Context, org, user, repo string) (map[string]any, error) {
	return credentials(ctx, &http.Client{Timeout: 10 * time.Second}, org, user, repo)
}

func credentials(ctx context.Context, client *http.Client, org, user, repo string) (map[string]any, error) {
	endpoint, token := os.Getenv("CDROP_CLOUD_CREDENTIALS_URL"), os.Getenv("CDROP_CLOUD_CREDENTIALS_TOKEN")
	if org == "" || user == "" || token == "" || endpoint == "" {
		return nil, errors.New("missing cloud credential scope or broker configuration")
	}
	payload, _ := json.Marshal(map[string]string{"org": org, "user": user, "repo": repo})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil || req.URL.Scheme != "https" || req.URL.Host == "" || req.URL.User != nil {
		return nil, errors.New("invalid cloud credential broker URL")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	failure := errors.New("cloud credential grant unavailable")
	if err != nil {
		return nil, failure
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, failure
	}
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	var grant map[string]any
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &grant) != nil || len(grant) == 0 {
		return nil, failure
	}
	for key := range grant {
		switch key {
		case "github":
			if repo == "" {
				return nil, failure
			}
		case "codex", "opencode", "pi", "extensions":
		default:
			return nil, failure
		}
	}
	return grant, nil
}
