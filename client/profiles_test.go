package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
)

func TestPrivateProfiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.save("https://a.example", "one", "machine:a", "fixture-private", true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.save("https://b.example", "two", "machine:b", "fixture-private", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Use("unknown.example"); err == nil {
		t.Fatal("selected missing server")
	}
	if v, err := store.Current(); err != nil || v != b {
		t.Fatal(v, err)
	}
	if v, err := store.Use("A.example:443/"); err != nil || v != a {
		t.Fatal(v, err)
	}
	list, err := store.Servers()
	if err != nil || len(list) != 2 || list[0] != a || list[1].Active {
		t.Fatal(list, err)
	}
	public, _ := json.Marshal(list)
	if strings.Contains(string(public), "fixture-private") || strings.Contains(string(public), a.generation) {
		t.Fatal("private fields exposed")
	}
	if _, err := store.save(a.Server, "one", "machine:new", "replacement", true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Local(t.Context(), a); err == nil {
		t.Fatal("old generation accepted")
	}
	if _, err := store.Logout(""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Current(); err == nil {
		t.Fatal("silently switched after logout")
	}
	if _, err := store.credential(b); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "profiles.json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("unsafe profile file", err)
	}
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Servers(); err == nil {
		t.Fatal("accepted public profiles")
	}
	if err = os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err = Open(dir); err == nil {
		t.Fatal("accepted public directory")
	}
}

func TestDeviceRejectsUnexpectedOrigin(t *testing.T) {
	for _, raw := range []string{"http://example.org", "https://user@example.org", "https://example.org/path", "https://example.org?query", "https://example.org#fragment"} {
		if _, err := Server(raw); err == nil {
			t.Fatal(raw)
		}
	}
	store, err := Open(filepath.Join(t.TempDir(), "home"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/device/start" {
			t.Error("unexpected poll")
		}
		fmt.Fprint(w, `{"code":"ABCD-EFGH","poll":"fixture","verification_uri":"https://other.example/auth/device"}`)
	}))
	defer server.Close()
	if _, err = store.Login(t.Context(), server.URL, "test", func(string, string) { t.Error("prompted") }); err == nil {
		t.Fatal("accepted other origin")
	}
}

func TestSetupDoesNotReplaceConcurrentLogin(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "home"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/device/start":
			fmt.Fprint(w, `{"code":"ABCD-EFGH","poll":"fixture"}`)
		case "/auth/device/poll":
			fmt.Fprint(w, `{"approved":true,"credential":"late","machine_id":"late"}`)
		default:
			t.Error("unexpected device endpoint")
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	var concurrent Profile
	_, err = store.Setup(t.Context(), server.URL, "test", "", func(string, string) {
		var saveErr error
		concurrent, saveErr = store.save(server.URL, "other", "machine:other", "fixture", true)
		if saveErr != nil {
			t.Fatal(saveErr)
		}
	})
	if err == nil {
		t.Fatal("setup overwrote a newer login")
	}
	if got, err := store.Current(); err != nil || got != concurrent {
		t.Fatal(got, err)
	}
}

func TestPresenceAndCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	s := &session{ctx: ctx, calls: make(chan call), cancel: make(chan string)}
	registered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.presence(login{Name: "test", Machine: "machine:test"}, 10*time.Millisecond, registered)
	}()
	for i, name := range []string{"machines.register", "machines.heartbeat", "machines.heartbeat"} {
		select {
		case c := <-s.calls:
			if c.request.Name != name {
				t.Fatal(c.request.Name)
			}
			if i < 2 {
				select {
				case <-registered:
					t.Fatal("ready too soon")
				default:
				}
			} else {
				select {
				case <-registered:
				default:
					t.Fatal("not ready")
				}
			}
			c.reply <- core.Response{Result: json.RawMessage(`{"id":"test"}`)}
		case err := <-done:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
	<-done
}
