package contextdrop

import (
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const module = "contextdrop.dev/context-drop"

// mayUse lists, for each folder, the folders its code may import beside itself. A package is held to the
// row of the nearest folder above it, and a row "x/*" is for each folder in x by itself. Only code is held
// to it: a test may import anything, since a server test that drives a real client is how the two are
// tested together. A new folder needs a row here, or a place in exempt.
var mayUse = map[string][]string{
	"core":           {"extensions/sdk"},
	"client":         {"core", "mods", "extensions/sdk"},
	"server":         {"core", "mods", "mods/service", "extensions/sdk", "web", "."},
	"mods":           {},                 // types and client
	"mods/service":   {"mods", "server"}, // runs mods, on the server's database
	"web":            {},
	"extensions/sdk": {},
	"extensions/*":   {"core", "extensions/sdk"}, // each first-party extension
}

// exempt are the folders with no rule: cmd puts the others together into programs, e2e is only tests,
// and the root (".") holds only the installer.
var exempt = []string{"cmd", "e2e", "."}

// folderOf is the folder a package is in, by its path under the module, and what that folder may use:
// ok is false for a folder with no row.
func folderOf(pkg string) (folder string, uses []string, ok bool) {
	for dir := pkg; dir != "."; dir = path.Dir(dir) {
		if uses, ok := mayUse[dir]; ok {
			return dir, uses, true
		}
		if uses, ok := mayUse[path.Dir(dir)+"/*"]; ok {
			return dir, uses, true
		}
	}
	return strings.Split(pkg, "/")[0], nil, false
}

// testHelper reports whether a package is what tests share (orgtest, logintest): it is named for a test,
// is held to nothing, and no code may import it.
func testHelper(pkg string) bool { return strings.HasSuffix(pkg, "test") }

// goList runs `go list` over the module, printing each package as its path, a tab, and the list asked
// for (Imports or Deps), and returns the two for each. It looks at every Go file first: `go test` then
// knows these tests read them, and runs them again when one changes instead of answering from its cache.
func goList(t *testing.T, list string, args ...string) map[string][]string {
	t.Helper()
	readGoFiles.Do(func() {
		_ = filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git") {
				return fs.SkipDir
			}
			if strings.HasSuffix(path, ".go") {
				_, err = os.Stat(path)
			}
			return err
		})
	})
	cmd := exec.Command("go", append([]string{"list", "-f", `{{.ImportPath}}{{"\t"}}{{join .` + list + ` " "}}`}, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %v: %v\n%s", args, err, &stderr)
	}
	// With -test a package built for a test is listed as "path [path.test]". Fields leaves the path as
	// a word of its own, and the bracketed one names no package, so it is never taken for an import.
	pkgs := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		pkg, listed, _ := strings.Cut(line, "\t")
		pkgs[pkg] = strings.Fields(listed)
	}
	return pkgs
}

// readGoFiles lets goList look at the Go files once for all three tests.
var readGoFiles sync.Once

// inModule is a package's path under the module, and whether it is one of the module's.
func inModule(pkg string) (string, bool) {
	if pkg == module {
		return ".", true
	}
	return strings.CutPrefix(pkg, module+"/")
}

func TestFoldersUseOnlyWhatTheyMay(t *testing.T) {
	for full, imports := range goList(t, "Imports", "./...") {
		pkg, _ := inModule(full)
		from, uses, ok := folderOf(pkg)
		switch {
		case slices.Contains(exempt, from), testHelper(pkg):
			continue
		case !ok:
			t.Errorf("%s is in a folder with no row in mayUse", pkg)
			continue
		}
		for _, imported := range imports {
			dep, ours := inModule(imported)
			if !ours {
				continue
			}
			if to, _, _ := folderOf(dep); testHelper(dep) || to != from && !slices.Contains(uses, to) {
				t.Errorf("%s imports %s: %s may use only %v, and no test helper", pkg, dep, from, uses)
			}
		}
	}
}

// under reports whether a package is dir or below it.
func under(pkg, dir string) bool { return pkg == dir || strings.HasPrefix(pkg, dir+"/") }

// cdrop is the client alone. It holds none of the server's code or what only a server needs, and
// SQLite only where client/agents reads the files Antigravity CLI keeps its conversations in.
func TestCdropHoldsNoServerCode(t *testing.T) {
	banned := []string{module + "/server", module + "/mods/service", module + "/web", "github.com/jackc/pgx", "cloud.google.com/go/storage"}
	for full, imports := range goList(t, "Imports", "-deps", "./cmd/cdrop") {
		if slices.ContainsFunc(banned, func(dir string) bool { return under(full, dir) }) {
			t.Errorf("cdrop is built with %s", full)
		}
		sqlite := slices.ContainsFunc(imports, func(dep string) bool { return under(dep, "modernc.org/sqlite") })
		if pkg, ours := inModule(full); ours && pkg != "client/agents" && sqlite {
			t.Errorf("%s imports SQLite, which only client/agents may", pkg)
		}
	}
}

// The core knows no extension by name: neither its code nor its tests are built with a first-party
// extension, only with the contract in extensions/sdk.
func TestCoreIsBuiltWithoutExtensions(t *testing.T) {
	core := []string{"-test", "./client/...", "./core/...", "./mods/...", "./server/...", "./cmd/cdrop", "./cmd/context-drop-server", "./cmd/context-drop-mods"}
	for pkg, deps := range goList(t, "Deps", core...) {
		for _, dep := range deps {
			if rel, ours := inModule(dep); ours && under(rel, "extensions") && !under(rel, "extensions/sdk") {
				t.Errorf("%s is built with %s", pkg, dep)
			}
		}
	}
}
