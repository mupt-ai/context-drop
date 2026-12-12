package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const localAddr = "127.0.0.1:3210"

func send(p *panel, body string, modify func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://"+localAddr+"/action", strings.NewReader(body))
	r.Header.Set("Origin", "http://"+localAddr)
	r.Header.Set("X-Thingus", "local")
	if modify != nil {
		modify(r)
	}
	w := httptest.NewRecorder()
	p.serve(localAddr).ServeHTTP(w, r)
	return w
}

func TestPanelUsesOnlyLocalTarget(t *testing.T) {
	p := panel{run: stub(nil)}
	for _, modify := range []func(*http.Request){
		func(r *http.Request) { r.Host = "example.com" },
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Set("Origin", "http://localhost:3210") },
		func(r *http.Request) { r.Header.Del("X-Thingus") },
		func(r *http.Request) { r.Method = "OPTIONS" },
		func(r *http.Request) { r.URL.Path = "/other" },
	} {
		w := send(&p, `{"action":"state"}`, modify)
		if w.Code != 403 {
			t.Errorf("status %d", w.Code)
		}
	}
	w := send(&p, `{"action":"state"}`, nil)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "sensitive") {
		t.Fatal(w.Body)
	}
	var result struct{ Value workspace }
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	v := result.Value
	if v.State != "ready" || !v.Online || v.Accept != "mine" || v.Sessions[0].App != "codex-desktop" || v.Agents[0].Name != "editor" {
		t.Fatalf("got %+v", v)
	}
	for _, input := range []string{`[]`, `{`, strings.Repeat("x", 8193)} {
		if w := send(&p, input, nil); w.Code != 400 {
			t.Errorf("status %d", w.Code)
		}
	}
	if w := send(&p, `{"action":"unsupported"}`, nil); w.Code != 409 {
		t.Error(w.Code)
	}
}

func TestOnlyUseProjectPickedLocally(t *testing.T) {
	p := panel{run: stub(nil), pick: func(context.Context) (string, error) { return "/project", nil }}
	apply := `{"action":"apply","change":{"org":"hilltop","machine":"edit-pc","kind":"share-folder","folder":"/project"}}`
	if w := send(&p, apply, nil); w.Code != 409 {
		t.Fatal(w.Body)
	}
	if w := send(&p, `{"action":"folder"}`, nil); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := send(&p, apply, nil); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := send(&p, apply, nil); w.Code != 409 {
		t.Fatal(w.Body)
	}
}

func TestConnectOnlyWhenUnpaired(t *testing.T) {
	n := 0
	p := panel{run: stub(nil), join: func(_ context.Context, accept string, show func(approval)) error {
		if accept != "mine" {
			t.Fatal(accept)
		}
		n++
		show(approval{"https://example.org/approve", "XYZ"})
		return nil
	}}
	req := `{"action":"join","change":{"accept":"mine"}}`
	if w := send(&p, req, nil); !strings.Contains(w.Body.String(), "error") || n != 0 {
		t.Fatal(w.Body)
	}
	p.run = func(context.Context, ...string) ([]byte, error) { return nil, errJoin }
	if w := send(&p, strings.Replace(req, "mine", "garbage", 1), nil); n != 0 {
		t.Fatal(w.Body)
	}
	w := send(&p, req, nil)
	if !w.Flushed || n != 1 || !strings.Contains(w.Body.String(), "XYZ") || !strings.Contains(w.Body.String(), "Connected") {
		t.Fatal(w.Body)
	}
}
func TestSetupEvents(t *testing.T) {
	for _, input := range []string{
		`{"event":"approval","url":"invalid","code":"abc"}`,
		`{"event":"approval","url":"http://example.test","code":"abc"}`,
		`{"event":"approval","url":"https://example.test"}`,
		`{}`, `{"event":"done"}?`,
	} {
		if readSetup(strings.NewReader(input), func(approval) { t.Fatal("unexpected approval") }) {
			t.Fatal(input)
		}
	}
	var got approval
	if !readSetup(strings.NewReader(`{"event":"approval","code":"abc","url":"https://example.test"} {"event":"done"}`), func(a approval) { got = a }) || got.Code != "abc" {
		t.Fatal(got)
	}
}
func TestInstallNeverOverwrites(t *testing.T) {
	root := t.TempDir()
	if err := installIn(root, bytes.NewBufferString("one")); err != nil {
		t.Fatal(err)
	}
	if err := installIn(root, bytes.NewBufferString("two")); !errors.Is(err, errInstall) {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "cdrop"))
	if err != nil || string(data) != "one" {
		t.Fatal(err, string(data))
	}
	files, _ := os.ReadDir(root)
	if len(files) != 1 {
		t.Fatal(files)
	}
}

func TestToolPathPreservesUserOrder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Mac search path uses Unix paths")
	}
	for _, inherited := range []string{"/usr/bin:/bin", "/custom:/usr/bin", ""} {
		got := toolPath("/home/editor", inherited)
		want := "/home/editor/.local/bin:/opt/homebrew/bin:/usr/local/bin"
		if inherited != "" {
			want = inherited + ":" + want
		}
		if got != want {
			t.Errorf("tool path %q, want %q", got, want)
		}
	}
}
