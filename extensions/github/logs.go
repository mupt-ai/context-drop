package github

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	gh "contextdrop.dev/context-drop/extensions/github/api"
	"contextdrop.dev/context-drop/extensions/internal/bridge"
)

var ansiColor = regexp.MustCompile("\x1b\\[[0-9;]*m")

func (p provider) jobLog(ctx context.Context, c bridge.Client, g bridge.Grant, in gh.JobLogInput) (gh.Result, error) {
	if in.Tail == 0 {
		in.Tail = 100
	}
	if in.JobID <= 0 || in.Tail < 1 || in.Tail > 2000 {
		return gh.Result{}, bridge.ErrProvider
	}
	token, root, err := p.repo(ctx, c, g, in.Target, map[string]string{"actions": "read"})
	if err != nil {
		return gh.Result{}, err
	}
	endpoint := c.Config.APIURL + root + "/actions/jobs/" + strconv.FormatInt(in.JobID, 10) + "/logs"
	client := http.Client{Transport: c.Config.Transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return gh.Result{}, bridge.ErrProvider
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := client.Do(req)
	if err != nil {
		return gh.Result{}, bridge.ErrProvider
	}
	if res.StatusCode == http.StatusFound {
		// The signed location is sensitive. Use a new bearer-free request and
		// flatten errors so neither the URL nor its query escapes to the caller.
		loc, err := res.Location()
		res.Body.Close()
		if err != nil || loc.Scheme != "https" || loc.User != nil || loc.Port() != "" || !logHost(loc.Hostname()) {
			return gh.Result{}, bridge.ErrProvider
		}
		req, err = http.NewRequestWithContext(ctx, "GET", loc.String(), nil)
		if err != nil {
			return gh.Result{}, bridge.ErrProvider
		}
		res, err = client.Do(req)
		if err != nil {
			return gh.Result{}, bridge.ErrProvider
		}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return gh.Result{}, bridge.ErrProvider
	}
	const keep = 256 << 10
	const limit = 64 << 20
	buf := make([]byte, keep)
	var total int
	for {
		n, err := io.ReadFull(res.Body, buf[total%keep:])
		total += n
		if total > limit {
			return gh.Result{}, bridge.ErrProvider
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return gh.Result{}, bridge.ErrProvider
		}
	}
	if total < keep {
		buf = buf[:total]
	} else if offset := total % keep; offset != 0 {
		buf = append(buf[offset:], buf[:offset]...)
	}
	lines := strings.Split(strings.TrimSuffix(ansiColor.ReplaceAllString(string(buf), ""), "\n"), "\n")
	return result(map[string]any{"job_id": in.JobID, "text": strings.Join(lines[max(0, len(lines)-in.Tail):], "\n"), "byte_truncated": total > keep})
}

func logHost(host string) bool {
	host = strings.ToLower(host)
	return strings.HasSuffix(host, ".blob.core.windows.net") || strings.HasSuffix(host, ".actions.githubusercontent.com")
}
