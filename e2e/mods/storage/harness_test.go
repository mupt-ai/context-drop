package storage

import (
	"context"
	"crypto/rand"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/e2e/internal/harness"
)

func build(t *testing.T) string {
	t.Helper()
	return harness.Build(t, "../../../cmd/cdrop", "../../../cmd/modkit-demo")
}

type host struct {
	dir  string
	env  []string
	stop func()
}

func start(t *testing.T, dir, db string) host {
	t.Helper()
	env := []string{"HOME=" + t.TempDir(), "CDROP_RELAY_TOKEN=" + rand.Text()}
	var args []string
	if db != "" {
		args = append(args, "-postgres")
	}
	endpoint, stop := harness.Start(t, filepath.Join(dir, "modkit-demo"), append(env, "DATABASE_URL="+db), args...)
	return host{dir, append(env, "CDROP_RELAY_URL="+endpoint), stop}
}

func (h host) cli(t *testing.T, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(h.dir, "cdrop"), args...)
	cmd.Env = h.env
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
