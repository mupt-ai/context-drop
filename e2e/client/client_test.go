// Package client exercises the installed CLI protocol with a real core relay,
// synthetic device approval and in-memory modkit handlers.
package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/client"
	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/e2e/internal/harness"
	"contextdrop.dev/context-drop/modkit"
	people "contextdrop.dev/context-drop/mods/people/api"
)

func until(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for daemon")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDeviceDaemon(t *testing.T) {
	binary := filepath.Join(harness.Build(t, "../../cmd/cdrop"), "cdrop")
	// Keep the socket path short even on Darwin.
	dir, err := os.MkdirTemp("/tmp", "cdrop-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	store, err := client.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	const id = "machine:fixture"
	var opened, online, registered, beats, polls atomic.Int32
	relay := core.New(core.Config{
		Authenticate: func(_ context.Context, token string) (core.Identity, error) {
			if token != "fixture-credential" {
				return core.Identity{}, errors.New("invalid token")
			}
			return core.Identity{ID: id, Namespace: "org"}, nil
		},
		Authorize: func(_ context.Context, subject core.Identity, _ core.Access) bool { return subject.ID == id },
		Connection: func(_ string, _ core.Identity, open bool) {
			if open {
				opened.Add(1)
				online.Add(1)
			} else {
				online.Add(-1)
			}
		},
	})
	defer relay.Close()
	host := modkit.NewHost(relay, "org")
	defer host.Close()
	type machine struct {
		ID string `json:"id"`
	}
	type registration struct {
		Name string `json:"name"`
	}
	err = host.Install(modkit.Definition{Name: "machines", Methods: map[string]modkit.Method{
		"register": modkit.Handle("register", func(ctx modkit.Context, in registration) (machine, error) {
			if ctx.Caller().ID != id || in.Name == "" {
				t.Error("wrong registration")
			}
			registered.Add(1)
			return machine{"fixture"}, nil
		}),
		"heartbeat": modkit.Handle("heartbeat", func(_ modkit.Context, _ struct{}) (machine, error) {
			if registered.Load() == 0 {
				t.Error("heartbeat before registration")
			}
			beats.Add(1)
			return machine{"fixture"}, nil
		}),
	}}, modkit.Definition{Name: "people", Methods: map[string]modkit.Method{
		"get": modkit.Handle("lookup", func(ctx modkit.Context, in people.ByID) (people.Person, error) {
			if ctx.Caller().ID != id || beats.Load() == 0 {
				t.Error("unexpected caller or missing heartbeat")
			}
			return people.Person{ID: in.ID, Name: "Ada"}, nil
		}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/ws", relay)
	mux.HandleFunc("POST /auth/device/start", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Machine string }
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.Machine == "" {
			t.Error("missing device name")
		}
		fmt.Fprintf(w, `{"code":"ABCD-EFGH","poll":"fixture-poll","verification_uri":"http://%s/auth/device","expires_in":600}`, r.Host)
	})
	mux.HandleFunc("POST /auth/device/poll", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Poll string }
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.Poll != "fixture-poll" {
			t.Error("wrong poll")
		}
		if polls.Add(1) == 1 {
			fmt.Fprint(w, `{"approved":false}`)
			return
		}
		fmt.Fprint(w, `{"approved":true,"credential":"fixture-credential","machine_id":"fixture"}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	defer store.Logout(server.URL)
	run := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = []string{"CDROP_HOME=" + dir}
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "fixture-credential") || strings.Contains(string(out), "fixture-poll") {
			t.Fatal("sensitive CLI output")
		}
		if err != nil {
			t.Fatalf("%v: %s (%v)", args, out, err)
		}
		return string(out)
	}
	login := run("login", server.URL, "--no-browser")
	if !strings.Contains(login, server.URL+"/auth/device") || !strings.Contains(login, "ABCD-EFGH") {
		t.Fatal(login)
	}
	if !strings.Contains(run("servers", "--json"), id) {
		t.Fatal("missing login")
	}
	run("use", server.URL)
	if !strings.Contains(run("mods", "--json"), people.GetMethod) {
		t.Fatal("missing method")
	}
	if !strings.Contains(run("people", "get", "42"), "Ada") {
		t.Fatal("lookup failed")
	}
	profile, err := store.Current()
	if err != nil {
		t.Fatal(err)
	}
	local, err := store.Local(t.Context(), profile)
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for i := range 8 {
		group.Go(func() {
			key := fmt.Sprint(i)
			got, err := people.Get(local, key)
			if err != nil || got.ID != key {
				t.Errorf("wrong reply for %s: %v %v", key, got, err)
			}
		})
	}
	group.Wait()
	if opened.Load() != 1 || registered.Load() != 1 {
		t.Fatal("daemon did not reuse the connection")
	}
	relay.Disconnect("org", id)
	until(t, func() bool { return registered.Load() == 2 && beats.Load() >= 2 })
	if !strings.Contains(run("call", "people.get", "--id", "43"), "Ada") {
		t.Fatal("reconnect failed")
	}
	run("logout")
	until(t, func() bool { return online.Load() == 0 })
	if _, err = local.Discover(); err == nil {
		t.Fatal("old daemon still usable")
	}
	if strings.TrimSpace(run("servers", "--json")) != "[]" {
		t.Fatal("logout retained profile")
	}
}
