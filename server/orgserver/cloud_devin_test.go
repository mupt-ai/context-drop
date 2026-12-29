package orgserver

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

type devinTransport func(*http.Request) *http.Response

func (f devinTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }
func devinReply(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
}

func TestDevinLifecycle(t *testing.T) {
	ctx := t.Context()
	a := cloudAccount{Token: "cog_fixture", Organization: "org-a"}
	d := newDevinCloud().(*devinCloud)
	const sessions = "/v3/organizations/org-a/sessions"
	const path = sessions + "/devin-123"
	const session = `{"session_id":"devin-123","status":"running","url":"https://other.invalid/"}`
	steps := []struct{ request, body, reply string }{
		{"GET /v3/self", "", `{"principal_type":"pat_user","devin_sessions_org_id":"org-a"}`},
		{"POST " + sessions, `{"repos":["a/b"],"prompt":"Repo: a/b\nfix","title":"test","platform":"windows"}`, session},
		{"GET " + path, "", `{"session_id":"devin-123","status":"running","status_detail":"waiting_for_approval"}`},
		{"GET " + path + "/messages?first=200", "", `{"items":[{"source":"user","message":"fix"}],"end_cursor":"a&b","has_next_page":true}`},
		{"GET " + path + "/messages?first=200&after=a%26b", "", `{"items":[{"source":"devin","message":"ok cog_fixture"}],"has_next_page":false}`},
		{"POST " + path + "/messages", `{"message":"continue"}`, session},
		{"DELETE " + path, "", session},
	}
	d.client.Transport = devinTransport(func(r *http.Request) *http.Response {
		if len(steps) == 0 {
			t.Fatal("unexpected request")
		}
		step := steps[0]
		steps = steps[1:]
		if r.URL.Scheme != "https" || r.URL.Host != "api.devin.ai" || r.Method+" "+r.URL.RequestURI() != step.request || r.Header.Get("Authorization") != "Bearer "+a.Token || r.Header.Get("X-Cog-Org-Id") != a.Organization {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		if step.body != "" {
			var got, want any
			if json.NewDecoder(r.Body).Decode(&got) != nil || json.Unmarshal([]byte(step.body), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("unexpected body %v", got)
			}
		}
		return devinReply(step.reply)
	})
	if err := d.Validate(ctx, a); err != nil {
		t.Fatal(err)
	}
	s, err := d.Start(ctx, a, cloudStart{Repo: "a/b", Prompt: "fix", Name: "test", Environment: "windows"})
	if err != nil || s.Status != "working" || s.URL != "https://app.devin.ai/sessions/devin-123" {
		t.Fatal(s, err)
	}
	s, err = d.Read(ctx, a, s.ID)
	if err != nil || s.Status != "blocked" || s.Transcript != "user: fix\ndevin: ok [redacted]\n" {
		t.Fatal(s, err)
	}
	if err = d.Send(ctx, a, s.ID, "continue"); err != nil {
		t.Fatal(err)
	}
	if err = d.Stop(ctx, a, s.ID); err != nil {
		t.Fatal(err)
	}
	if len(steps) != 0 {
		t.Fatal("missing requests")
	}
}

func TestDevinRejectsUnsafeRequests(t *testing.T) {
	ctx := t.Context()
	a := cloudAccount{Token: "cog_fixture", Organization: "org-a"}
	d := newDevinCloud().(*devinCloud)
	d.client.Transport = devinTransport(func(*http.Request) *http.Response { t.Fatal("unexpected network call"); return nil })
	if err := d.Validate(ctx, cloudAccount{Token: a.Token}); err == nil {
		t.Fatal("ambiguous organization")
	}
	if _, err := d.Start(ctx, a, cloudStart{Ref: "main"}); !errors.Is(err, errCloudUnsupported) {
		t.Fatal(err)
	}
	if err := d.Stop(ctx, a, "devin-../other"); err == nil {
		t.Fatal("invalid session")
	}
	if err := d.Validate(ctx, cloudAccount{Token: a.Token, Organization: "../other"}); err == nil {
		t.Fatal("invalid organization")
	}
	for _, body := range []string{`{"principal_type":"service_user","devin_sessions_org_id":"org-a"}`, `{"principal_type":"pat_user","devin_sessions_org_id":"org-b"}`, strings.Repeat(" ", 4<<20) + `{"principal_type":"pat_user","devin_sessions_org_id":"org-a"}`} {
		d.client.Transport = devinTransport(func(*http.Request) *http.Response { return devinReply(body) })
		if d.Validate(ctx, a) == nil {
			t.Fatal("accepted invalid identity response")
		}
	}
	d.client.Transport = devinTransport(func(r *http.Request) *http.Response {
		if r.URL.Host != "api.devin.ai" {
			t.Fatal("redirect followed")
		}
		resp := devinReply(a.Token)
		resp.StatusCode = 307
		resp.Header = http.Header{"Location": {"https://other.invalid/"}}
		return resp
	})
	if err := d.Send(ctx, a, "devin-123", "test"); err == nil || strings.Contains(err.Error(), a.Token) {
		t.Fatal("unsafe redirect response")
	}
}

func TestDevinStatus(t *testing.T) {
	for _, tc := range []struct{ state, detail, want string }{
		{"running", "waiting_for_user", "idle"}, {"running", "finished", "completed"}, {"exit", "user_request", "stopped"}, {"suspended", "out_of_quota", "blocked"}, {"error", "", "failed"}, {"unknown", "", "blocked"},
	} {
		s, err := (devinSession{ID: "devin-123", Status: tc.state, Detail: tc.detail}).session()
		if err != nil || s.Status != tc.want {
			t.Errorf("%v got %v %v", tc, s, err)
		}
	}
}
