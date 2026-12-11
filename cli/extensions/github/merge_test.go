package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const testBase = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const priorHead = "cccccccccccccccccccccccccccccccccccccccc"

func TestSquashRequiresCompleteEvidence(t *testing.T) {
	for _, name := range []string{"success", "draft", "stale", "unresolved on page two", "repeated cursor", "partial graphql", "missing required", "no checks", "checks forbidden", "statuses forbidden", "too many suites", "checks incomplete", "late failing run", "late pending status", "unknown conclusion", "neutral findings", "spoofed neutral", "prior head failed", "unrelated prior head", "verified neutral", "sha changed", "merge refused", "missing on head", "wrong app", "unverified workflow", "unavailable rules", "app-bound status", "superseded failure", "ruleset only", "checks only", "contexts only", "no protection data", "missing classic context"} {
		t.Run(name, func(t *testing.T) {
			merges := 0
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reply := func(v any) {
					if err := json.NewEncoder(w).Encode(v); err != nil {
						t.Error(err)
					}
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/pulls/12"):
					reply(object{"node_id": "PR_1", "state": "open", "draft": name == "draft", "head": object{"sha": testHead}, "base": object{"ref": "trunk", "sha": testBase, "repo": object{"full_name": "octo/docs"}}})
				case strings.HasSuffix(r.URL.Path, "/check-suites"):
					n := 1
					if name == "too many suites" {
						n = 1001
					}
					reply(object{"total_count": n})
				case strings.HasSuffix(r.URL.Path, "/check-runs"):
					if name == "checks forbidden" {
						w.WriteHeader(403)
						return
					}
					total := 101
					if name == "no checks" {
						total = 0
					}
					sha := testHead
					if strings.Contains(r.URL.Path, priorHead) {
						sha = priorHead
						total = 1
					}
					rows := []object{}
					start := 0
					if r.URL.Query().Get("page") == "2" {
						start = 100
					}
					for i := start; i < min(start+100, total); i++ {
						run := object{"id": i + 1, "head_sha": sha, "name": "tests", "status": "completed", "conclusion": "success"}
						if i == 0 {
							run["name"] = "Cursor Bugbot"
							run["app"] = object{"slug": "cursor", "id": 1210556}
							switch name {
							case "unknown conclusion":
								run["conclusion"] = "skipped"
							case "verified neutral", "neutral findings", "spoofed neutral", "prior head failed", "unrelated prior head":
								if sha == testHead {
									run["conclusion"] = "neutral"
									run["output"] = object{"summary": "No file changed since the last review."}
									if name == "neutral findings" {
										run["output"] = object{"summary": "Found issues"}
									}
									if name == "spoofed neutral" {
										run["app"] = object{"slug": "cursor", "id": 123}
									}
								} else if name == "prior head failed" {
									run["conclusion"] = "failure"
								}
							}
						}
						if i == 100 && name == "late failing run" {
							run["conclusion"] = "failure"
						}
						rows = append(rows, run)
					}
					if name == "checks incomplete" {
						rows = nil
					}
					reply(object{"total_count": total, "check_runs": rows})
				case strings.HasSuffix(r.URL.Path, "/statuses"):
					if name == "statuses forbidden" {
						w.WriteHeader(403)
						return
					}
					total := 101
					if name == "no checks" {
						total = 0
					}
					start := 0
					if r.URL.Query().Get("page") == "2" {
						start = 100
					}
					rows := []object{}
					for i := start; i < min(start+100, total); i++ {
						state := "success"
						if i == 100 && name == "late pending status" {
							state = "pending"
						}
						context := fmt.Sprint("build-", i)
						if name == "superseded failure" && i == 100 {
							context = "build-0"
							state = "failure"
						}
						rows = append(rows, object{"id": i + 1, "context": context, "state": state, "creator": object{"login": "checks[bot]", "type": "Bot"}})
					}
					reply(rows)
				case strings.HasSuffix(r.URL.Path, "/rules/branches/trunk"):
					if name == "unavailable rules" {
						w.WriteHeader(403)
						return
					}
					if name == "unverified workflow" {
						reply([]object{{"type": "workflows"}})
						return
					}
					context := "build-0"
					id := 0
					if name == "missing on head" {
						context = "absent"
					}
					if name == "wrong app" {
						id = 888
					}
					if name == "app-bound status" {
						id = 123
					}
					reply([]object{{"type": "required_status_checks", "parameters": object{"required_status_checks": []object{{"context": context, "integration_id": id}}}}})
				case strings.HasSuffix(r.URL.Path, "/branches/trunk"):
					var classic any = object{"checks": []object{}, "contexts": []string{"tests"}}
					switch name {
					case "ruleset only", "missing on head":
						classic = nil
					case "checks only":
						classic = object{"checks": []object{{"context": "tests"}}}
					case "contexts only":
						classic = object{"contexts": []string{"build-0"}}
					case "missing classic context":
						classic = object{"contexts": []string{"not-on-head"}}
					case "no protection data":
						reply(object{"name": "trunk", "protected": true})
						return
					}
					reply(object{"name": "trunk", "protected": true, "protection": object{"required_status_checks": classic}})
				case r.URL.Path == "/apps/checks":
					reply(object{"id": 123, "slug": "checks"})
				case r.URL.Path == "/graphql":
					var body struct {
						Query     string
						Variables object
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if strings.Contains(body.Query, "PriorHead") {
						after := testHead
						if name == "unrelated prior head" {
							after = testBase
						}
						reply(object{"data": object{"node": object{"timelineItems": object{"nodes": []object{{"beforeCommit": object{"oid": priorHead}, "afterCommit": object{"oid": after}}}}}}})
						return
					}
					if name == "partial graphql" {
						reply(object{"errors": []object{{"message": "denied"}}})
						return
					}
					next := body.Variables["after"] == nil
					state := "CLEAN"
					if name == "missing required" {
						state = "BLOCKED"
					}
					sha := testHead
					if name == "sha changed" && !next {
						sha = priorHead
					}
					ok := next || name != "unresolved on page two"
					threads := object{"nodes": []object{{"isResolved": ok}}, "pageInfo": object{"hasNextPage": next || name == "repeated cursor", "endCursor": "page2"}}
					reply(object{"data": object{"node": object{"headRefOid": sha, "baseRefOid": testBase, "baseRefName": "trunk", "state": "OPEN", "isDraft": false, "mergeStateStatus": state, "reviewThreads": threads}}})
				case strings.HasSuffix(r.URL.Path, "/merge"):
					merges++
					var b object
					if err := json.NewDecoder(r.Body).Decode(&b); err != nil || len(b) != 2 || b["sha"] != testHead || b["merge_method"] != "squash" || r.Method != "PUT" {
						t.Errorf("merge request %s %v", r.Method, b)
					}
					reply(object{"merged": name != "merge refused", "sha": priorHead})
				default:
					t.Error(r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer mock.Close()
			sha := testHead
			if name == "stale" {
				sha = priorHead
			}
			_, err := (apiClient{base: mock.URL}).write(t.Context(), "squash_merge_pr", Input{Repo: "octo/docs", PR: 12, HeadSHA: sha})
			pass := name == "success" || name == "verified neutral" || name == "app-bound status" || name == "superseded failure" || name == "ruleset only" || name == "checks only" || name == "contexts only"
			expected := 0
			if pass || name == "merge refused" {
				expected = 1
			}
			if (err == nil) != pass || merges != expected {
				t.Fatalf("mutations=%d err=%v", merges, err)
			}
		})
	}
}
