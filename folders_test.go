package contextdrop

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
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
	"core":              {},
	"modkit":            {"core"},
	"mods/storage":      {"modkit"},
	"mods/counter":      {"modkit"},
	"shared":            {},
	"client":            {"shared", "legacy/agentapi", "legacy/hireapi", "legacy/mods", "legacy/bundled", "extensions/sdk"},
	"services/server":   {"shared", "legacy/agentapi", "legacy/hireapi", "legacy/mods", "legacy/modsserver", "extensions/sdk", "web", "."},
	"legacy/e2e":        {}, // product stack tests only
	"legacy/mods":       {"shared", "legacy/agentapi", "legacy/hireapi"},
	"legacy/agentapi":   {"extensions/sdk"},
	"legacy/hireapi":    {"legacy/agentapi"},
	"legacy/modsserver": {"legacy/mods", "services/server"}, // runs mods, on the server's database
	"legacy/bundled":    {"client", "legacy/agentapi", "legacy/mods"},
	"web":               {},
	"extensions/sdk":    {},
	"extensions/*":      {"shared", "legacy/agentapi", "legacy/hireapi", "extensions/sdk"}, // each first-party extension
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

// pkg is a package as `go list` tells of it: its path, what it imports, and with -deps all it is built with.
type pkg struct {
	ImportPath    string
	Imports, Deps []string
}

// goList runs `go list` over the module. It walks the module first: `go test` then knows these tests
// depend on every folder walked and the files in it, and runs them again when one changes instead of
// answering from its cache.
func goList(t *testing.T, args ...string) []pkg {
	t.Helper()
	walk.Do(func() {
		_ = filepath.WalkDir(".", func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git") {
				return fs.SkipDir
			}
			return nil
		})
	})
	cmd := exec.Command("go", append([]string{"list", "-json=ImportPath,Imports,Deps"}, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %v: %v\n%s", args, err, &stderr)
	}
	var pkgs []pkg
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var p pkg
		if err := dec.Decode(&p); err != nil {
			t.Fatal(err)
		}
		pkgs = append(pkgs, p)
	}
	return pkgs
}

// walk lets goList walk the module once for all three tests.
var walk sync.Once

// inModule is a package's path under the module, and whether it is one of the module's.
func inModule(pkg string) (string, bool) {
	if pkg == module {
		return ".", true
	}
	return strings.CutPrefix(pkg, module+"/")
}

func TestFoldersUseOnlyWhatTheyMay(t *testing.T) {
	for _, p := range goList(t, "./...") {
		name, _ := inModule(p.ImportPath)
		from, uses, ok := folderOf(name)
		switch {
		case slices.Contains(exempt, from), testHelper(name):
			continue
		case !ok:
			t.Errorf("%s is in a folder with no row in mayUse", name)
			continue
		}
		for _, imported := range p.Imports {
			dep, ours := inModule(imported)
			if !ours {
				continue
			}
			if to, _, _ := folderOf(dep); testHelper(dep) || to != from && !slices.Contains(uses, to) {
				t.Errorf("%s imports %s: %s may use only %v, and no test helper", name, dep, from, uses)
			}
		}
	}
}

// under reports whether a package is dir or below it.
func under(pkg, dir string) bool { return pkg == dir || strings.HasPrefix(pkg, dir+"/") }

// cdrop is the client alone. It holds none of the server's code or what only a server needs, and
// SQLite only where client/agents reads the files Antigravity CLI keeps its conversations in.
func TestCdropHoldsNoServerCode(t *testing.T) {
	banned := []string{module + "/services/server", module + "/legacy/modsserver", module + "/web", "github.com/jackc/pgx", "cloud.google.com/go/storage"}
	for _, p := range goList(t, "-deps", "./cmd/cdrop") {
		if slices.ContainsFunc(banned, func(dir string) bool { return under(p.ImportPath, dir) }) {
			t.Errorf("cdrop is built with %s", p.ImportPath)
		}
		sqlite := slices.ContainsFunc(p.Imports, func(dep string) bool { return under(dep, "modernc.org/sqlite") })
		if name, ours := inModule(p.ImportPath); ours && name != "client/agents" && sqlite {
			t.Errorf("%s imports SQLite, which only client/agents may", name)
		}
	}
}

// The core knows no extension by name: neither its code nor its tests are built with a first-party
// extension, only with the contract in extensions/sdk.
func TestCoreIsBuiltWithoutExtensions(t *testing.T) {
	core := []string{"-test", "./client/...", "./shared/...", "./modkit/...", "./mods/...", "./services/server/...", "./legacy/...", "./cmd/cdrop", "./cmd/context-drop-server", "./cmd/context-drop-mods"}
	for _, p := range goList(t, core...) {
		for _, dep := range p.Deps {
			if name, ours := inModule(dep); ours && under(name, "extensions") && !under(name, "extensions/sdk") {
				t.Errorf("%s is built with %s", p.ImportPath, dep)
			}
		}
	}
}

// Import checks miss provider routes, commands and icons embedded as strings.
// The managed entrypoint assembles extensions. Tests can exercise real providers.
func TestCoreHasNoSlackDependenciesInSource(t *testing.T) {
	provider := regexp.MustCompile(`(?i)(^|[^a-z0-9])slack([^a-z0-9]|$)`)
	for _, root := range []string{"client", "core", "shared", "modkit", "services/server", "legacy", "mods", "extensions/sdk", "web/console", "web/shared", "services/hires/src", "cmd/cdrop", "cmd/context-drop-server", "cmd/context-drop-mods"} {
		err := filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "testdata" || d.Name() == "node_modules" || testHelper(file)) {
				return fs.SkipDir
			}
			if d.IsDir() || strings.HasSuffix(file, "_test.go") || strings.Contains(file, ".test.") {
				return nil
			}
			switch filepath.Ext(file) {
			case ".go", ".js", ".ts", ".css", ".html", ".md":
				b, err := os.ReadFile(file)
				if err != nil {
					return err
				}
				if provider.Match(b) {
					t.Errorf("%s contains a Slack reference, keep provider behavior in the extension", file)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
