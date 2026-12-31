package native

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func build(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", dir, "../../cmd/cdrop", "../../cmd/modkit-demo")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	return dir
}

type host struct {
	dir  string
	env  []string
	stop func()
}

func start(t *testing.T, dir, db string) host {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
	endpoint := "http://" + ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	// The CLI receives only relay credentials. Give each server run a fresh home.
	env := []string{"HOME=" + t.TempDir(), "CDROP_RELAY_URL=" + endpoint, "CDROP_RELAY_TOKEN=" + rand.Text()}
	args := []string{"-port", port}
	if db != "" {
		args = append(args, "-postgres")
	}
	cmd := exec.Command(filepath.Join(dir, "modkit-demo"), args...)
	cmd.Env = append(env, "DATABASE_URL="+db)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("native host: %v", err)
			}
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Error("native host failed to shut down")
		}
	})
	t.Cleanup(stop)

	client := http.Client{Timeout: time.Second}
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		res, err := client.Get(endpoint + "/health")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusNoContent {
				return host{dir, env, stop}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("native host did not become ready")
	return host{}
}

func (h host) cli(t *testing.T, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(h.dir, "cdrop"), args...)
	cmd.Env = h.env
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
