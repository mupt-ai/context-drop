package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"testing"

	gh "contextdrop.dev/context-drop/extensions/github/api"
)

func TestVerifiedBranchEvidence(t *testing.T) {
	const pull = `{"number":7,"merged":true,"base":{"ref":"main","repo":{"id":22}},"head":{"ref":"feature/a"}}`
	const check = `"action":"completed","check_run":{"name":"main","conclusion":"success","pull_requests":[` + pull + `]}`
	for _, tc := range []struct{ header, fields, kind string }{
		{"pull_request", `"action":"closed","pull_request":` + pull, "pull_request.merged"},
		{"check_run", check, "check_run.completed"},
		{"check_run", strings.Replace(check, `"id":22`, `"id":23`, 1), ""},
		{"check_run", strings.Replace(check, pull, pull+","+pull, 1), ""},
	} {
		body := []byte(`{"installation":{"id":42},"repository":{"id":22,"full_name":"org/repo"},` + tc.fields + `}`)
		mac := hmac.New(sha256.New, []byte("fixture"))
		mac.Write(body)
		h := http.Header{}
		h.Set("X-GitHub-Event", tc.header)
		h.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
		ev, err := (provider{}).Event("fixture", h, body)
		if err != nil {
			t.Fatal(err)
		}
		if tc.kind == "" {
			if !ev.Ignore {
				t.Error("accepted ambiguous or foreign check")
			}
			continue
		}
		if ev.Ignore || ev.Account != "42" || ev.Target != "org/repo#7" || ev.Kind != tc.kind || ev.Thread == "" || ev.Thread != gh.BranchThread("main", "feature/a") || strings.Contains(ev.Thread, "feature/a") {
			t.Errorf("incorrect %s evidence: %+v", tc.kind, ev)
		}
	}
}
