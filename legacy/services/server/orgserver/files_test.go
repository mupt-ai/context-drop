package orgserver

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/services/server/db"
	"contextdrop.dev/context-drop/legacy/services/server/files"
	"contextdrop.dev/context-drop/legacy/services/server/storage"
)

func TestFilePolicyDuringRollingUpgrade(t *testing.T) {
	addr := testDatabase(t)
	old, err := db.Open(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	err = old.Migrate(schema + `;
CREATE TABLE drop_policies (org TEXT PRIMARY KEY, policy TEXT NOT NULL);
INSERT INTO orgs (id, join_token_hash, created_at) VALUES ('lab', 'a', '1'), ('team', 'b', '2');
INSERT INTO drop_policies (org, policy) VALUES ('lab', 'private'), ('team', 'decide')`)
	if err != nil {
		t.Fatal(err)
	}

	open := func() *Server {
		t.Helper()
		store, err := OpenStore(addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		return &Server{store: store}
	}
	check := func(s *Server, org, want string) {
		t.Helper()
		got, _, err := s.FilePolicy(org)
		if err != nil || got != want {
			t.Fatalf("FilePolicy(%q) = %q, %v, want %q", org, got, err, want)
		}
	}

	s := open()
	check(s, "lab", "private")
	check(s, "team", "decide")
	// The previous revision can still update the policy while the new one serves requests.
	if _, err := old.Exec("UPDATE drop_policies SET policy='public' WHERE org='lab'"); err != nil {
		t.Fatal(err)
	}
	check(s, "lab", "public")
	reopened := open()
	check(reopened, "lab", "public")
	check(reopened, "team", "decide")
}

func TestFileAccess(t *testing.T) {
	l := newLab(t)
	_, token, _, err := l.server.store.Join(l.invite(l.ada), "desk")
	if err != nil {
		t.Fatal(err)
	}
	h := files.NewServer(files.Options{BaseURL: "https://cdrop.dev", Orgs: l.server, Store: storage.NewLocal(t.TempDir()), DefaultTTL: time.Hour, MaxTTL: time.Hour, MaxBytes: 100}).Handler()
	set := func(b *browser, value string, want int) {
		t.Helper()
		if code := b.call("PUT", "org/file-policy?org=lab", true, map[string]string{"policy": value}, nil); code != want {
			t.Fatalf("policy %s: %d", value, code)
		}
	}
	if l.state(l.ada).FilePolicy != "public" || l.state(l.bob).FilePolicy != "" {
		t.Fatal("wrong owner default")
	}
	set(l.bob, "private", 403)
	set(l.ada, "unknown", 400)
	upload := func(path, visibility, ttl string, want int) string {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader("secret"))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Visibility", visibility)
		r.Header.Set("X-TTL", ttl)
		r.Header.Set("Content-Type", "text/plain")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("upload %s %s: %d %s", path, visibility, w.Code, w.Body)
		}
		var out struct{ ID string }
		if want == 201 {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return "/f/" + out.ID
	}
	const route = "/v1/lab/files"
	upload("/v1/files", "", "", 401)
	upload("/v1/acme/files", "", "", 401)
	upload(route, "private", "", 403)
	public := upload(route, "", "", 201)
	set(l.ada, "private", 200)
	// A concurrent old revision reads the same policy set by the new console.
	var oldPolicy string
	if err := l.server.store.db.QueryRow("SELECT policy FROM drop_policies WHERE org='lab'").Scan(&oldPolicy); err != nil || oldPolicy != "private" {
		t.Fatalf("old revision reads policy %q, %v; want private", oldPolicy, err)
	}
	upload(route, "public", "", 403)
	private := upload(route, "", "", 201)
	set(l.ada, "decide", 200)
	fallback := upload(route, "", "", 201)
	explicit := upload(route, "private", "", 201)
	open := upload(route, "public", "", 201)
	expired := upload(route, "private", "1ns", 201)
	set(l.ada, "public", 200)
	get := func(path, method, span string, b *browser, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Range", span)
		if b != nil {
			u, _ := url.Parse(b.base)
			for _, c := range b.c.Jar.Cookies(u) {
				r.AddCookie(c)
			}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		if want >= 300 && (strings.Contains(w.Body.String(), "secret") || w.Header().Get("Content-Disposition") != "") {
			t.Fatal("leak")
		}
		return w
	}
	get(public, "GET", "", nil, 200)
	get(open, "GET", "", nil, 200)
	get(expired, "GET", "", l.ada, 410)
	for _, path := range []string{private, fallback, explicit} {
		get(path, "GET", "", nil, 401)
		get(path, "HEAD", "", nil, 401)
		get(path, "GET", "bytes=1-", nil, 401)
		get(path, "HEAD", "", l.bob, 200)
		w := get(path, "GET", "bytes=1-3", l.bob, 206)
		if w.Body.String() != "ecr" || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatal(w)
		}
	}
	if err := l.server.store.RemovePerson("lab", l.bob.me().User.ID); err != nil {
		t.Fatal(err)
	}
	get(private, "GET", "", l.bob, 403)
	get(private, "HEAD", "", l.bob, 403)
	get(private, "GET", "bytes=1-3", l.bob, 403)
	// A fresh browser returns from the synthetic OAuth provider to a local file only.
	b := newBrowser(t, l.srv.URL)
	l.p.Seat(ada)
	res, err := b.c.Get(l.srv.URL + "/auth/github/start?next=" + private)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), "0;url="+private) {
		t.Fatal(string(body))
	}
	get(private, "GET", "", b, 200)
	l.server.ConsoleURL = "https://app.cdrop.dev"
	if got := get("https://cdrop.dev"+private, "GET", "", nil, 302).Header().Get("Location"); got != l.server.ConsoleURL+private {
		t.Fatal(got)
	}
	// The cross-site redirect lacks a Strict cookie. Retry locally once, then
	// require login if the browser really has no session.
	for _, tc := range []struct {
		site string
		code int
		text string
	}{{"cross-site", 200, "0;url=" + private + `"`}, {"same-origin", 401, "/auth/github/start?next=" + private}} {
		r := httptest.NewRequest("GET", l.server.ConsoleURL+private+"?resume=1", nil)
		r.Header.Set("Sec-Fetch-Site", tc.site)
		r.Header.Set("Sec-Fetch-Mode", "navigate")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.text) || strings.Contains(w.Body.String(), "secret") {
			t.Fatalf("navigation: %d %s", w.Code, w.Body)
		}
	}
	get(l.server.ConsoleURL+private, "GET", "", l.ada, 200)
	get(l.server.ConsoleURL+private, "GET", "", l.bob, 403)
	if localPath(private) != private || localPath(private+"?next=//evil") != "/" {
		t.Fatal("unsafe return")
	}
}
