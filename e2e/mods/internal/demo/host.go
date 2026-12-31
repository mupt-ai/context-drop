// Package demo runs the native host and CLI for mod end-to-end tests.
package demo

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

func Build(t *testing.T) string {
	t.Helper()
	return harness.Build(t, "contextdrop.dev/context-drop/cmd/cdrop", "contextdrop.dev/context-drop/cmd/modkit-demo")
}

type Host struct {
	dir  string
	env  []string
	Stop func()
}

func Start(t *testing.T, dir, db, namespace string) Host {
	t.Helper()
	env := []string{"HOME=" + t.TempDir(), "CDROP_RELAY_TOKEN=" + rand.Text()}
	args := []string{"-namespace", namespace}
	if db != "" {
		args = append(args, "-postgres")
	}
	endpoint, stop := harness.Start(t, filepath.Join(dir, "modkit-demo"), append(env, "DATABASE_URL="+db), args...)
	return Host{dir, append(env, "CDROP_RELAY_URL="+endpoint), stop}
}

func (h Host) CLI(t *testing.T, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(h.dir, "cdrop"), args...)
	cmd.Env = h.env
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
