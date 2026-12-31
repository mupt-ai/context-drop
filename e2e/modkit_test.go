package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercise just the two Go binaries. No Deno, cloud, organization or daemon.
func TestNativeMods(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-o", dir, "../cmd/cdrop", "../cmd/modkit-demo")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	port := fmt.Sprint(freePort(t))
	endpoint := "http://127.0.0.1:" + port
	env := append(os.Environ(), "HOME="+dir, "CDROP_RELAY_URL="+endpoint, "CDROP_RELAY_TOKEN=test-client")
	demo := exec.CommandContext(ctx, filepath.Join(dir, "modkit-demo"), "-port", port)
	demo.Env = env
	demo.Stderr = os.Stderr
	if err := demo.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = demo.Process.Signal(os.Interrupt)
		if err := demo.Wait(); err != nil {
			t.Error(err)
		}
	}()
	client := http.Client{Timeout: time.Second}
	poll(t, 5*time.Second, "native host", func() bool {
		res, err := client.Get(endpoint + "/health")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == http.StatusNoContent
	})
	run := func(ok bool, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, filepath.Join(dir, "cdrop"), args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if (err == nil) != ok {
			t.Fatalf("%v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	list := run(true, "mods", "--json")
	if !strings.Contains(list, "counter.increment") || strings.Contains(list, "storage.") {
		t.Fatal(list)
	}
	if !strings.Contains(run(true, "counter", "increment", "--help"), "integer") {
		t.Fatal("missing schema")
	}
	if got := run(true, "counter", "increment"); got != "1" {
		t.Fatal(got)
	}
	if got := run(true, "counter", "increment"); got != "2" {
		t.Fatal(got)
	}
	run(false, "storage", "get", "--key", "count")
	run(false, "counter", "increment", "--json", `{"caller":"admin"}`)
	if got := run(true, "call", "counter.increment"); got != "3" {
		t.Fatal(got)
	}
}
