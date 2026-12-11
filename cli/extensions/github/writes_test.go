package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDeleteBranchRequiresUnusedHeadAndBase(t *testing.T) {
	for _, name := range []string{"main", "master", "default", "open head", "open base", "missing data", "unused"} {
		t.Run(name, func(t *testing.T) {
			deleted := false
			branch := "work/topic"
			if name == "main" || name == "master" {
				branch = name
			}
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var op struct {
					Query     string
					Variables object
				}
				json.NewDecoder(r.Body).Decode(&op)
				if r.URL.Path != "/graphql" || r.Method != "POST" {
					t.Error(r.URL, r.Method)
				}
				if strings.Contains(op.Query, "mutation") {
					if op.Variables["id"] != "real-branch" {
						t.Error(op.Variables)
					}
					deleted = true
					fmt.Fprint(w, `{"data":{"deleteRef":{"clientMutationId":null}}}`)
					return
				}
				if op.Variables["ref"] != "refs/heads/"+branch || op.Variables["branch"] != branch || !strings.Contains(op.Query, "associatedPullRequests(states:[OPEN]") || !strings.Contains(op.Query, "pullRequests(baseRefName:$branch,states:[OPEN]") {
					t.Error(op)
				}
				def := "trunk"
				if name == "default" {
					def = branch
				}
				var head any = 0
				if name == "open head" {
					head = 1
				}
				if name == "missing data" {
					head = nil
				}
				base := 0
				if name == "open base" {
					base = 1
				}
				json.NewEncoder(w).Encode(object{"data": object{"repository": object{"defaultBranchRef": object{"name": def}, "ref": object{"id": "real-branch", "name": branch, "prefix": "refs/heads/", "associatedPullRequests": object{"totalCount": head}}, "pullRequests": object{"totalCount": base}}}})
			}))
			defer mock.Close()
			_, err := (apiClient{base: mock.URL}).deleteBranch(t.Context(), Input{Repo: "octo/docs", Branch: branch})
			if deleted != (name == "unused") || (err == nil) != deleted {
				t.Fatalf("deleted=%v err=%v", deleted, err)
			}
		})
	}
}
func TestRebasePinsHeadOnSameRepositoryBranch(t *testing.T) {
	for _, name := range []string{"ok", "stale", "fork", "protected", "default"} {
		t.Run(name, func(t *testing.T) {
			mutated := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/octo/docs/pulls/7":
					repo := "octo/docs"
					if name == "fork" {
						repo = "elsewhere/docs"
					}
					json.NewEncoder(w).Encode(object{"state": "open", "node_id": "PR_7", "head": object{"ref": "topic", "sha": testHead, "repo": object{"full_name": repo}}, "base": object{"repo": object{"full_name": "octo/docs"}}})
				case "/repos/octo/docs":
					def := "trunk"
					if name == "default" {
						def = "topic"
					}
					fmt.Fprintf(w, `{"default_branch":%q}`, def)
				case "/repos/octo/docs/branches/topic":
					fmt.Fprintf(w, `{"name":"topic","protected":%t}`, name == "protected")
				case "/graphql":
					var body struct {
						Query     string
						Variables object
					}
					json.NewDecoder(r.Body).Decode(&body)
					if !strings.Contains(body.Query, "updateMethod:REBASE") || !strings.Contains(body.Query, "expectedHeadOid:$sha") || body.Variables["id"] != "PR_7" || body.Variables["sha"] != testHead {
						t.Error(body)
					}
					mutated = true
					fmt.Fprint(w, `{"data":{"updatePullRequestBranch":{"pullRequest":{"id":"PR_7"}}}}`)
				default:
					t.Error("unexpected route", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			sha := ""
			if name == "stale" {
				sha = priorHead
			}
			_, err := (apiClient{base: server.URL}).rebase(t.Context(), Input{Repo: "octo/docs", PR: 7, HeadSHA: sha})
			if mutated != (name == "ok") || (err == nil) != mutated {
				t.Fatalf("mutated=%v err=%v", mutated, err)
			}
		})
	}
}

func TestIssueCommentCloseAndRerun(t *testing.T) {
	title, body := "triage", "updated"
	for _, tc := range []struct {
		tool         string
		in           Input
		method, path string
		isPR         bool
	}{
		{"issue", Input{Action: "create", Title: &title}, "POST", "issues", false},
		{"issue", Input{Action: "update", Issue: 1, Body: &body}, "PATCH", "issues/1", false},
		{"issue", Input{Action: "close", Issue: 1}, "PATCH", "issues/1", false},
		{"issue", Input{Action: "close", Issue: 1}, "", "issues/1", true},
		{"comment", Input{Number: 1, Body: &body}, "POST", "issues/1/comments", false},
		{"close_pr", Input{PR: 1}, "PATCH", "pulls/1", false},
		{"rerun_failed_ci", Input{RunID: 43}, "POST", "actions/runs/43/rerun-failed-jobs", false},
	} {
		mut := 0
		mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/repos/octo/docs/"+tc.path {
				t.Error(r.URL)
			}
			if r.Method == "GET" {
				if tc.isPR {
					fmt.Fprint(w, `{"number":1,"pull_request":{}}`)
				} else {
					fmt.Fprint(w, `{"number":1}`)
				}
				return
			}
			mut++
			if r.Method != tc.method {
				t.Error(r.Method)
			}
			if tc.tool == "rerun_failed_ci" {
				w.WriteHeader(201)
				return
			}
			fmt.Fprint(w, `{"number":1,"state":"closed","id":234}`)
		}))
		tc.in.Repo = "octo/docs"
		_, err := (apiClient{base: mock.URL}).write(t.Context(), tc.tool, tc.in)
		mock.Close()
		want := 1
		if tc.isPR {
			want = 0
		}
		if mut != want || (err != nil) != tc.isPR {
			t.Fatalf("%s: %d mutations, %v", tc.tool, mut, err)
		}
	}
}

func TestWriteChecksBothRepositoryGrants(t *testing.T) {
	host := &memoryHost{}
	pat, err := host.Seal("test-pat")
	if err != nil {
		t.Fatal(err)
	}
	host.record = install{Account: "octo", PAT: pat}
	var requested []string
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer test-pat" {
			t.Error("missing API credential")
		}
		switch r.URL.Path {
		case "/user/repos":
			fmt.Fprint(w, `[{"full_name":"octo/docs"}]`)
		case "/repos/octo/docs/issues/1/comments":
			fmt.Fprint(w, `{"id":19}`)
		default:
			t.Errorf("unexpected API request %v", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer mock.Close()
	e := Ext{base: mock.URL, host: host}
	body := "hello"
	for _, tc := range []struct {
		repo    string
		scope   []string
		calls   int
		success bool
	}{
		{"octo/docs", nil, 0, false}, {"octo/docs", []string{"octo/other"}, 0, false},
		{"octo/other", []string{"*"}, 1, false}, {"octo/docs", []string{"octo/docs"}, 2, true},
	} {
		requested = nil
		out, err := e.execute(t.Context(), "acme", tc.scope, "comment", Input{Repo: tc.repo, Number: 1, Body: &body})
		if (err == nil) != tc.success || len(requested) != tc.calls {
			t.Fatalf("%+v: calls=%v %v", tc, requested, err)
		}
		if tc.success && (strings.Contains(fmt.Sprint(out), "test-pat") || requested[1] != "POST /repos/octo/docs/issues/1/comments") {
			t.Fatalf("unexpected response or write %v %v", out, requested)
		}
	}
}
