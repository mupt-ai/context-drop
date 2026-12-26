package orgserver

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCoreDoesNotDependOnExtensions fails if any core package or its tests
// (internal/..., cmd/cdrop, cmd/context-drop-server, cmd/context-drop-mods)
// transitively imports any first-party extension under extensions/...
func TestCoreDoesNotDependOnExtensions(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}

	if _, err := os.Stat(filepath.Join(dir, "internal", "extensions")); !os.IsNotExist(err) {
		t.Fatalf("cli/internal/extensions must not exist")
	}

	const forbidden = "contextdrop.dev/context-drop/extensions/"
	pkgs := []string{
		"./internal/...",
		"./cli/internal/...",
		"./api/orgserver/...",
		"./api/servermain/...",
		"./server",
		"./cli/cmd/cdrop",
		"./api/cmd/context-drop-server",
		"./api/cmd/context-drop-mods",
	}
	args := append([]string{"list", "-test", "-f", `{{.ImportPath}}{{"\t"}}{{join .Deps " "}}`}, pkgs...)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list failed: %v\n%s", err, stderr.String())
	}

	var violations []string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		pkg, depsStr, _ := strings.Cut(line, "\t")
		for _, dep := range strings.Fields(depsStr) {
			if dep == strings.TrimSuffix(forbidden, "/") || strings.HasPrefix(dep, forbidden) {
				violations = append(violations, pkg+" -> "+dep)
			}
		}
	}
	if len(violations) > 0 {
		t.Fatalf("core packages must not depend on first-party extensions:\n  %s", strings.Join(violations, "\n  "))
	}
}
