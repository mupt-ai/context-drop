// Package github connects an org to GitHub for repository-scoped reads.
package github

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
	"slices"
	"strconv"
	"strings"
	"time"
)

const apiBase = "https://api.github.com"

var repoPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/[a-z0-9_.-]+$`)

func RepoName(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if !repoPattern.MatchString(s) || strings.HasSuffix(s, "/.") || strings.HasSuffix(s, "/..") {
		return "", errors.New("give a GitHub repository as owner/repo")
	}
	return s, nil
}

type apiClient struct{ base, token string }

var transport = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type httpError int

func (e httpError) Error() string { return fmt.Sprintf("GitHub returned HTTP %d", int(e)) }

func (c apiClient) request(ctx context.Context, method, path string, body any, accept string) (*http.Response, error) {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, in)
	if err != nil {
		return nil, errors.New("invalid GitHub request")
	}
	req.Header.Set("Accept", accept)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := transport.Do(req)
	if err != nil {
		return nil, errors.New("GitHub request failed")
	}
	return res, nil
}
func (c apiClient) json(ctx context.Context, method, path string, in, out any) error {
	res, err := c.request(ctx, method, path, in, "application/json")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return httpError(res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20+1))
	if err != nil || len(b) > 8<<20 {
		return errors.New("GitHub response exceeded the read limit")
	}
	if err = json.Unmarshal(b, out); err != nil {
		return errors.New("GitHub returned invalid JSON")
	}
	return nil
}
func (c apiClient) get(ctx context.Context, path string, out any) error {
	return c.json(ctx, "GET", path, nil, out)
}

type repository struct {
	FullName string `json:"full_name"`
}

func (c apiClient) catalog(ctx context.Context, app bool) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	names := []string{}
	for page := 1; ; page++ {
		q := "?per_page=100&page=" + strconv.Itoa(page)
		var batch []repository
		if app {
			var out struct{ Repositories []repository }
			if err := c.get(ctx, "/installation/repositories"+q, &out); err != nil {
				return nil, err
			}
			batch = out.Repositories
		} else if err := c.get(ctx, "/user/repos"+q, &batch); err != nil {
			return nil, err
		}
		for _, r := range batch {
			n, err := RepoName(r.FullName)
			if err != nil {
				return nil, err
			}
			names = append(names, n)
		}
		if len(batch) < 100 {
			break
		}
		if page >= 1000 {
			return nil, errors.New("GitHub repository catalog exceeds 100000 repositories")
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}
func query(path string, values url.Values) string {
	if len(values) == 0 {
		return path
	}
	return path + "?" + values.Encode()
}
