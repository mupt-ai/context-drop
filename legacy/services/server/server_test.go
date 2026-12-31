package server_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestExternalModuleBuildsWithBlankImport proves that an external Go module outside this
// repository can build a custom Context Drop server by importing contextdrop.dev/context-drop/legacy/services/server
// and blank-importing an extension package (one file + one blank import).
func TestExternalModuleBuildsWithBlankImport(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping external module build in -short mode")
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cliDir := filepath.Dir(filepath.Dir(wd))
	rawMod, err := os.ReadFile(filepath.Join(cliDir, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	goVersion := "1.24"
	for _, line := range strings.Split(string(rawMod), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "go" {
			goVersion = f[1]
			break
		}
	}

	extDir := t.TempDir()
	// Copy go.sum so `go build -mod=mod` resolves cached transitive deps without hitting the network.
	if rawSum, err := os.ReadFile(filepath.Join(cliDir, "go.sum")); err == nil {
		if err := os.WriteFile(filepath.Join(extDir, "go.sum"), rawSum, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	goMod := "module example.com/custom-context-drop-server\n\n" +
		"go " + goVersion + "\n\n" +
		"require contextdrop.dev/context-drop/legacy v0.0.0\n\n" +
		"replace contextdrop.dev/context-drop/legacy => " + filepath.ToSlash(cliDir) + "\n"
	if err := os.WriteFile(filepath.Join(extDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}

	mainSrc := `package main

import (
	_ "contextdrop.dev/context-drop/legacy/extensions/example"

	"contextdrop.dev/context-drop/legacy/services/server"
)

func main() {
	server.Main()
}
`
	if err := os.WriteFile(filepath.Join(extDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(extDir, "custom-server")
	cmd := exec.Command("go", "build", "-mod=mod", "-o", bin, ".")
	cmd.Dir = extDir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("go build external module failed: %v\n%s", err, out.String())
	}

	// Verify the built binary executes --help cleanly.
	helpCmd := exec.Command(bin, "--help")
	helpOut, err := helpCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("custom-server --help failed: %v\n%s", err, string(helpOut))
	}
	if !strings.Contains(string(helpOut), "Run the Context Drop HTTP server") {
		t.Fatalf("unexpected --help output:\n%s", string(helpOut))
	}
}
