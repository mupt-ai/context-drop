package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

func TestSignedWatch(t *testing.T) {
	ctx := t.Context()
	h := &watchHost{}
	h.record = install{ID: 12, Account: "octo"}
	var reads atomic.Int32
	var success atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/installation/repositories":
			fmt.Fprint(w, `{"repositories":[{"full_name":"octo/docs"}]}`)
		case "/graphql":
			reads.Add(1)
			state := "PENDING"
			if success.Load() {
				state = "SUCCESS"
			}
			fmt.Fprintf(w, `{"data":{"repository":{"nameWithOwner":"octo/docs","pullRequest":{"id":"node","state":"OPEN","headRefOid":"abc","baseRefName":"main","commits":{"nodes":[{"commit":{"oid":"abc","statusCheckRollup":{"state":%q}}}]}}}}}`, state)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer srv.Close()
	worker := func() *Ext {
		return &Ext{host: h, base: srv.URL, WebhookSecret: "key", wake: make(chan struct{}, 1), tokens: map[tokenKey]cachedToken{{org: "acme", install: 12, profile: "read"}: {token: "token", expires: time.Now().Add(time.Hour)}}}
	}
	e := worker()
	mux := http.NewServeMux()
	e.Public(mux)
	caller := extensionapi.Caller{Org: "acme", Machine: "agent-ops", ReplyTo: subscriber, FollowUpRef: "ref"}
	if _, err := e.subscribe(ctx, caller, json.RawMessage(`{"repo":"octo/docs","pr":42}`)); err != nil {
		t.Fatal(err)
	}
	post := func(event, body, key string, want int) {
		r := httptest.NewRequest("POST", "/v1/github/webhook", strings.NewReader(body))
		r.Header.Set("X-GitHub-Event", event)
		m := hmac.New(sha256.New, []byte(key))
		m.Write([]byte(body))
		r.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", m.Sum(nil)))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%d for %s", w.Code, event)
		}
	}
	const prefix = `{"installation":{"id":12},"repository":{"full_name":"Octo/Docs"},`
	const check = prefix + `"check_run":{"head_sha":"abc","conclusion":"failure"}}`
	post("check_run", check, "wrong", 401)
	for _, body := range []string{strings.Replace(check, "12", "13", 1), strings.Replace(check, "Docs", "Secret", 1), strings.Replace(check, "abc", "old", 1)} {
		post("check_run", body, "key", 204)
	}
	post("issue_comment", check, "key", 204)
	post("pull_request", prefix+`"number":43}`, "key", 204)
	e.scan(ctx)
	if reads.Load() != 1 {
		t.Fatal("irrelevant wake")
	}
	post("check_run", check, "key", 204)
	if len(e.wake) != 1 {
		t.Fatal("no signal")
	}
	worker().scan(ctx) // recover persisted hint after restart; payload says failure but API pending
	post("check_run", check, "key", 204)
	e.scan(ctx)
	if reads.Load() != 2 || len(h.messages) != 0 {
		t.Fatal("replay or stale delivery")
	}
	success.Store(true)
	post("push", prefix+`"ref":"refs/heads/main"}`, "key", 204)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { worker().scan(ctx) })
	}
	wg.Wait()
	if reads.Load() != 3 || len(h.messages) != 1 || !strings.Contains(h.messages[0], "green") {
		t.Fatal(reads.Load(), h.messages)
	}
}
