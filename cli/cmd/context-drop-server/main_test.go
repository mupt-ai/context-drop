package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/config"
)

type serverExitPanic int

func TestWantsHelp(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want bool
	}{
		{args: []string{"--help"}, want: true},
		{args: []string{"-h"}, want: true},
		{args: []string{"help"}, want: true},
		{args: nil, want: false},
		{args: []string{"--help", "extra"}, want: false},
	} {
		if got := wantsHelp(tt.args); got != tt.want {
			t.Fatalf("wantsHelp(%v) = %v, want %v", tt.args, got, tt.want)
		}
	}
}

func TestMainPrintsHelp(t *testing.T) {
	oldArgs, oldExit, oldStdout := os.Args, exit, os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Args = []string{"context-drop-server", "--help"}
	exit = func(code int) { t.Fatalf("exit(%d) called", code) }
	os.Stdout = writer
	defer func() {
		os.Args, exit, os.Stdout = oldArgs, oldExit, oldStdout
		_ = reader.Close()
	}()
	main()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "Usage:\n  context-drop-server") {
		t.Fatalf("help output = %q", out)
	}
}

func TestRunRejectsInvalidConfig(t *testing.T) {
	t.Setenv("CONTEXT_DROP_PROXY_HOPS", "bad")
	err := run()
	if err == nil || !strings.Contains(err.Error(), "CONTEXT_DROP_PROXY_HOPS") {
		t.Fatalf("run() error = %v", err)
	}
}

func TestMainErrorExits(t *testing.T) {
	oldExit, oldStderr := exit, os.Stderr
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	exit = func(code int) { panic(serverExitPanic(code)) }
	os.Stderr = writer
	t.Setenv("CONTEXT_DROP_PROXY_HOPS", "bad")
	defer func() {
		exit, os.Stderr = oldExit, oldStderr
		_ = reader.Close()
		got := recover()
		if got != serverExitPanic(1) {
			t.Fatalf("recover() = %v", got)
		}
		_ = writer.Close()
	}()
	main()
	t.Fatal("main returned without exiting")
}

func TestRunWithConfigReturnsServeError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg := config.ServerConfig{Addr: listener.Addr().String(), Storage: "local", DataDir: t.TempDir()}
	err = runWithConfig(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("runWithConfig() error = %v", err)
	}
}

func TestRunWithConfigReturnsStoreError(t *testing.T) {
	cfg := config.ServerConfig{Storage: "unknown"}
	if err := runWithConfig(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "unknown CONTEXT_DROP_STORAGE") {
		t.Fatalf("runWithConfig() error = %v", err)
	}
}

func TestNewBackup(t *testing.T) {
	if b, err := newBackup(context.Background(), config.ServerConfig{Storage: "local"}); err != nil || b != nil {
		t.Fatalf("newBackup(local) = %v, %v", b, err)
	}
	if _, err := newBackup(context.Background(), config.ServerConfig{Storage: "gcs"}); err == nil || !strings.Contains(err.Error(), "gcs bucket is required") {
		t.Fatalf("newBackup(gcs) error = %v", err)
	}
}

func TestServeReturnsListenError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := &http.Server{Addr: listener.Addr().String(), Handler: http.NewServeMux()}
	err = serve(context.Background(), server, config.ServerConfig{Addr: server.Addr, Storage: "local"})
	if err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("serve() error = %v", err)
	}
}

func TestServeShutsDownOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	server := &http.Server{Addr: "127.0.0.1:0", Handler: http.NewServeMux()}
	if err := serve(ctx, server, config.ServerConfig{Addr: server.Addr, Storage: "local"}); err != nil && !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("serve() error = %v", err)
	}
}

// People sign in with the OAuth apps the environment names. A server with none has no accounts, and
// half an app stops it from starting rather than leaving a sign-in button that cannot work.
func TestSignInIsOnForTheConfiguredApps(t *testing.T) {
	vars := []string{"CONTEXT_DROP_GITHUB_CLIENT_ID", "CONTEXT_DROP_GITHUB_CLIENT_SECRET", "CONTEXT_DROP_GOOGLE_CLIENT_ID", "CONTEXT_DROP_GOOGLE_CLIENT_SECRET"}
	offered := func(set ...string) (string, error) {
		t.Helper()
		for _, v := range vars {
			value := ""
			if slices.Contains(set, v) {
				value = "x"
			}
			t.Setenv(v, value)
		}
		t.Setenv("CONTEXT_DROP_DATA_DIR", t.TempDir())
		cfg, err := config.LoadServerConfig()
		if err != nil {
			t.Fatal(err)
		}
		s, err := newOrgServer(context.Background(), cfg, nil)
		if err != nil {
			return "", err
		}
		mux := http.NewServeMux()
		s.Register(mux)
		req := httptest.NewRequest("GET", "/api/me", nil)
		req.Header.Set("X-Context-Drop", "web")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var me struct {
			Logins []string `json:"logins"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
			t.Fatal(err)
		}
		return strings.Join(me.Logins, " "), nil
	}
	for _, c := range []struct {
		want string
		set  []string
	}{{"", nil}, {"github", vars[:2]}, {"google", vars[2:]}, {"github google", vars}} {
		if got, err := offered(c.set...); err != nil || got != c.want {
			t.Errorf("sign-in with %v: %q, %v; want %q", c.set, got, err, c.want)
		}
	}
	for _, half := range vars {
		if _, err := offered(half); err == nil {
			t.Errorf("a server started with only %s", half)
		}
	}
}

func TestASelfHostedServerTurnsSlackOnWithNoSecrets(t *testing.T) {
	dir := t.TempDir()
	cfg := config.ServerConfig{Storage: "local", DataDir: dir}
	keys := make([]string, 2)
	for i := range keys {
		s, err := newOrgServer(context.Background(), cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range s.Extensions {
			names = append(names, e.Name())
		}
		if !slices.Contains(names, "slack") || !slices.Contains(names, "linear") {
			t.Fatalf("extensions %v, want slack and linear on", names)
		}
		b, err := os.ReadFile(filepath.Join(dir, "token.key"))
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = string(b)
	}
	// A restart keeps the key, or every stored token would stop opening.
	if keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("token keys %q then %q, want one kept key", keys[0], keys[1])
	}
}
