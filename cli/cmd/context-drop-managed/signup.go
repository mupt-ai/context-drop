package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// signupAlerts never queues work behind a slow webhook. Do not log URLs,
// request errors (which include the URL), payloads or response bodies.
func signupAlerts(raw string, transport http.RoundTripper) func(string) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "hooks.slack.com" || u.User != nil || !strings.HasPrefix(u.Path, "/services/") {
		return nil
	}
	client := &http.Client{
		Transport:     transport,
		Timeout:       4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	slots := make(chan struct{}, 16)
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return func(email string) {
		select {
		case slots <- struct{}{}:
		default:
			return
		}
		go func() {
			defer func() { <-slots }()
			body, _ := json.Marshal(map[string]any{
				"text":         "BANG! " + escape.Replace(email) + " signed up on Context Drop",
				"mrkdwn":       false,
				"link_names":   false,
				"unfurl_links": false,
				"unfurl_media": false,
			})
			if resp, err := client.Post(raw, "application/json", bytes.NewReader(body)); err == nil {
				resp.Body.Close()
			}
		}()
	}
}
