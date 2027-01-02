package server_test

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/e2e/internal/harness"
	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/server"
)

func TestMemberSwitching(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets")
	}
	root, err := os.MkdirTemp("", "org-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			json.NewEncoder(w).Encode(map[string]string{"access_token": r.FormValue("code")})
			return
		}
		id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		fmt.Fprintf(w, `{"sub":"%s","email":"%s@example.org","email_verified":true}`, id, id)
	}))
	defer provider.Close()
	google := auth.GoogleLogin("test", "test")
	google.TokenURL = provider.URL + "/token"
	google.UserURL = provider.URL + "/who"
	type browser func(method, path, data string) *http.Response
	workspace := func(slug, owner string) func(string) browser {
		if err := os.Mkdir(filepath.Join(root, slug), 0750); err != nil {
			t.Fatal(err)
		}
		origin := "https://" + slug + ".cdrop.dev"
		app, err := server.New(server.Config{MembershipRoot: root, PublicURL: origin, DatabaseURL: harness.FreshDatabase(t), OwnerEmail: owner + "@example.org", Logins: []*auth.Login{google}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { app.Close() })
		return func(person string) browser {
			var cookies []*http.Cookie
			request := func(method, path, data string) *http.Response {
				req := httptest.NewRequest(method, origin+path, strings.NewReader(data))
				req.Header.Set("Origin", origin)
				req.Header.Set("Content-Type", "application/json")
				for _, cookie := range cookies {
					req.AddCookie(cookie)
				}
				w := httptest.NewRecorder()
				app.ServeHTTP(w, req)
				res := w.Result()
				if len(res.Cookies()) > 0 {
					cookies = res.Cookies()
				}
				if res.StatusCode != 200 && res.StatusCode != 302 {
					t.Fatalf("%s %s: %d", person, path, res.StatusCode)
				}
				return res
			}
			next, err := request("GET", "/auth/google/start", "").Location()
			if err != nil {
				t.Fatal(err)
			}
			request("GET", "/auth/google/callback?code="+person+"&state="+next.Query().Get("state"), "")
			return request
		}
	}
	check := func(user browser, want ...string) {
		t.Helper()
		var session struct{ Memberships []string }
		if err := json.NewDecoder(user("GET", "/auth/session", "").Body).Decode(&session); err != nil || !slices.Equal(session.Memberships, want) {
			t.Fatalf("memberships %v, want %v: %v", session.Memberships, want, err)
		}
	}
	alpha := workspace("alpha", "alice")
	alice := alpha("alice")
	bob := workspace("beta", "bob")("bob")
	check(alice, "alpha")
	check(bob, "beta")
	res := alice("POST", "/invoke", `{"name":"auth.invite","input":{"email":"bob@example.org"}}`)
	var result map[string]any
	if err := json.NewDecoder(res.Body).Decode(&result); err != nil || result["error"] != nil {
		t.Fatal(err, result["error"])
	}
	check(bob, "beta") // an unaccepted invitation is not a membership
	invited := alpha("bob")
	// Unresponsive neighbors must not make a healthy org unusable.
	for _, slug := range []string{"aaa", "aab", "aac", "aad"} {
		if err := os.Mkdir(filepath.Join(root, slug), 0750); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", filepath.Join(root, slug, "member.sock"))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
	}
	check(invited, "alpha", "beta")
	check(bob, "beta", "alpha")
	check(alice, "alpha")
}
