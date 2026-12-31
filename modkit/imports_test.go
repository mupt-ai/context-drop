package modkit_test

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// Check production dependency graphs. Tests and distribution entrypoints can
// import implementations to assemble a host.
func TestModImportBoundaries(t *testing.T) {
	const prefix = "contextdrop.dev/context-drop/mods/"
	cmd := exec.Command("go", "list", "-json=ImportPath,Deps", "../mods/...")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v: %s", err, &stderr)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	for dec.More() {
		var pkg struct {
			ImportPath string
			Deps       []string
		}
		if err := dec.Decode(&pkg); err != nil {
			t.Fatal(err)
		}
		owner, sub, _ := strings.Cut(strings.TrimPrefix(pkg.ImportPath, prefix), "/")
		for _, dep := range pkg.Deps {
			path, ok := strings.CutPrefix(dep, prefix)
			if !ok {
				continue
			}
			other, part, _ := strings.Cut(path, "/")
			if part == "api" {
				continue
			}
			if owner != other || sub == "api" {
				t.Errorf("%s depends on %s. Import %s%s/api instead", pkg.ImportPath, dep, prefix, other)
			}
		}
	}
}
