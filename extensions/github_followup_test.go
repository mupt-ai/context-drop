package extensions_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	gh "contextdrop.dev/context-drop/extensions/github/api"
)

const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const numbered = `{"target":"org/repo#7"}`

func mintToken(permissions string) request {
	return request{"POST", "/app/installations/42/access_tokens", "Bearer app", `"permissions":{` + permissions + `},"repositories":["repo"]`, `{"token":"scoped"}`}
}
func readRepo(path, response string) request {
	return request{"GET", "/repos/org/repo" + path, "Bearer scoped", "", response}
}

func TestGithubContinuation(t *testing.T) {
	f := githubFixture(t)
	f.reject("read_pr", `{"target":"org/repo#7","page":2}`)
	f.reject("read_pr", `{"target":"org/repo#7","view":"../../other"}`)
	f.reject("read_issue", `{"target":"org/repo#7","page":-1}`)
	f.reject("list_runs", `{"target":"org/repo","page":10001}`)
	input := fmt.Sprintf(`{"target":"org/repo#7","view":"checks","sha":%q,"page":2}`, head)
	mint := mintToken(`"checks":"read","pull_requests":"read"`)
	pr := readRepo("/pulls/7", fmt.Sprintf(`{"number":7,"head":{"sha":%q}}`, head))
	f.requests = []request{mint, pr}
	f.reject("read_pr", strings.Replace(input, head, strings.Repeat("b", 40), 1))
	checks := readRepo("/commits/"+head+"/check-runs?per_page=20&page=2&filter=latest", fmt.Sprintf(`{"check_runs":[{"head_sha":%q,"name":"build"}]}`, head))
	f.requests = []request{mint, pr, checks}
	if !strings.Contains(f.call("read_pr", input), "build") {
		t.Fatal("missing check")
	}
	checks.response = `{"check_runs":[{"head_sha":"stale"}]}`
	f.requests = []request{mint, pr, checks}
	f.reject("read_pr", input)
	f.requests = []request{mintToken(`"issues":"read"`), readRepo("/issues/7", `{"number":7}`), readRepo("/issues/7/comments?per_page=20&page=3", `[]`)}
	f.call("read_issue", `{"target":"org/repo#7","page":3}`)
	f.requests = []request{mintToken(`"contents":"read"`), readRepo("/branches?per_page=20&page=2", `[]`)}
	f.call("list", `{"target":"org/repo","kind":"branches","page":2}`)
	f.requests = []request{mintToken(`"actions":"read"`), readRepo("/actions/runs/5/jobs?per_page=20&page=4", `{"jobs":[]}`)}
	f.call("list_runs", `{"target":"org/repo","run_id":5,"page":4}`)
	f.requests = []request{mintToken(`"contents":"read"`), readRepo("/contents/src?ref=main", `[{"name":"x","path":"src/x","download_url":"sensitive"}]`)}
	if out := f.call("read_file", `{"target":"org/repo","path":"src","ref":"main"}`); strings.Contains(out, "sensitive") || !strings.Contains(out, "src/x") {
		t.Fatal(out)
	}
}

func TestGithubIssueGuard(t *testing.T) {
	f := githubFixture(t)
	f.reject("update_issue", numbered)
	f.reject("update_issue", `{"target":"org/repo#7","title":" "}`)
	f.reject("close_issue", `{"target":"org/..#1"}`)
	f.reject("close_issue", `{"target":"foreign/repo#7"}`)
	mint := mintToken(`"issues":"write"`)
	for _, body := range []string{
		`{"id":1,"number":7,"state":"open","pull_request":{}}`,
		`{"id":1,"number":7,"state":"closed"}`,
		`{"id":1,"number":8,"state":"open"}`,
	} {
		f.requests = []request{mint, readRepo("/issues/7", body)}
		f.reject("close_issue", numbered)
	}
	open := readRepo("/issues/7", `{"id":1,"number":7,"state":"open"}`)
	f.requests = []request{mint, open, {"PATCH", "/repos/org/repo/issues/7", "Bearer scoped", `{"body":"","title":"new"}`, open.response}}
	f.call("update_issue", `{"target":"org/repo#7","title":"new","text":""}`)
	f.requests = []request{mint, open, {"PATCH", "/repos/org/repo/issues/7", "Bearer scoped", `{"state":"closed"}`, `{"id":1,"number":7,"state":"closed"}`}}
	f.call("close_issue", numbered)
}

func TestGithubWatch(t *testing.T) {
	f := githubFixture(t)
	mint := mintToken(`"checks":"read","contents":"read","pull_requests":"read","statuses":"read"`)
	poll := func(state, merge, ci string) request {
		return request{"POST", "/graphql", "Bearer scoped", `"variables":{"owner":"org","pr":7,"repo":"repo"}`, fmt.Sprintf(`{"data":{"repository":{"nameWithOwner":"org/repo","pullRequest":{"number":7,"id":"P","state":%q,"mergeStateStatus":%q,"headRefOid":%q,"commits":{"nodes":[{"commit":{"oid":%q,"statusCheckRollup":{"state":%q}}}]}}}}}`, state, merge, head, head, ci)}
	}
	prev := gh.Snapshot{Account: "42", Node: "P", SHA: head, State: "OPEN", CI: "PENDING"}
	raw, _ := json.Marshal(gh.WatchInput{Target: "org/repo#7", Previous: &prev})
	for _, tc := range []struct{ state, merge, ci, reason string }{
		{"OPEN", "CLEAN", "PENDING", ""}, {"OPEN", "CLEAN", "SUCCESS", ""}, {"OPEN", "CLEAN", "FAILURE", "CI failed"},
		{"OPEN", "CLEAN", "ERROR", "CI failed"}, {"OPEN", "BEHIND", "SUCCESS", "behind base"}, {"OPEN", "DIRTY", "FAILURE", "merge conflict"},
		{"CLOSED", "", "UNKNOWN", "closed"}, {"MERGED", "", "SUCCESS", "merged"}, {"OPEN", "CLEAN", "UNKNOWN", ""},
	} {
		f.requests = []request{mint, poll(tc.state, tc.merge, tc.ci)}
		var out struct{ Data gh.Observation }
		b := f.call("watch_pr", string(raw))
		if json.Unmarshal([]byte(b), &out) != nil || out.Data.CI != tc.ci || out.Data.Reason != tc.reason || out.Data.Terminal != (tc.reason != "") || out.Data.Changed != (tc.ci != "PENDING") {
			t.Fatal(b)
		}
	}
	good := poll("OPEN", "CLEAN", "SUCCESS")
	for _, bad := range []string{
		strings.Replace(good.response, `"oid":"`+head, `"oid":"stale`, 1),
		strings.Replace(good.response, `"id":"P"`, `"id":"other"`, 1),
		strings.Replace(good.response, `"org/repo"`, `"other/repo"`, 1),
		`{"errors":[{"message":"partial"}]}`,
	} {
		r := good
		r.response = bad
		f.requests = []request{mint, r}
		f.reject("watch_pr", string(raw))
	}
	f.reject("watch_pr", strings.Replace(string(raw), `"42"`, `"43"`, 1))
}

// A synthetic signed URL exercises the two transports without a socket.
type logTransport struct {
	f         *fixture
	redirect  string
	downloads int
}

func (l *logTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "fixture.invalid" {
		res, err := l.f.RoundTrip(r)
		if l.redirect != "" && r.URL.Path == "/repos/org/repo/actions/jobs/9/logs" {
			res.StatusCode = 302
			res.Header = http.Header{"Location": {l.redirect}}
		}
		return res, err
	}
	if r.URL.String() != "https://logs.blob.core.windows.net/log?s=fixture" || r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
		l.f.t.Fatal("unexpected redirect or credential forwarding")
	}
	l.downloads++
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", 300000) + "\nend\n"))}, nil
}
func TestGithubLogTail(t *testing.T) {
	f := githubFixture(t)
	tr := f.log
	f.reject("read_job_log", `{"target":"org/repo","job_id":0}`)
	f.reject("read_job_log", `{"target":"org/repo","job_id":9,"tail":2001}`)
	in := `{"target":"org/repo","job_id":9,"tail":1}`
	for _, loc := range []string{"http://logs.blob.core.windows.net/log", "https://evil.invalid/file", "https://logs.blob.core.windows.net/log?s=fixture"} {
		tr.redirect = loc
		f.requests = []request{mintToken(`"actions":"read"`), readRepo("/actions/jobs/9/logs", "")}
		if !strings.Contains(loc, "fixture") {
			f.reject("read_job_log", in)
			continue
		}
		out := f.call("read_job_log", in)
		if !strings.Contains(out, `"text":"end"`) || !strings.Contains(out, `"byte_truncated":true`) || tr.downloads != 1 {
			t.Fatal("log truncation")
		}
	}
}
