package contextdrop

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const module = "contextdrop.dev/context-drop"

// mayUse lists, for each folder, the folders its code may import beside itself. Only code is held to
// it: a test may import anything, since a server test that drives a real client is how the two are
// tested together. The programs under cmd/ put the folders together, so they have no row.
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

// folder is the row of mayUse a package is held to, by its path under the module ("." is the root).
func folder(pkg string) string {
	parts := strings.Split(pkg, "/")
	if len(parts) > 1 && (parts[0] == "extensions" || pkg == "mods/service") {
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

// goList runs `go list` over the module and returns its lines. It looks at every Go file first: `go test`
// then knows these tests read them, and runs them again when one changes instead of answering from its cache.
func goList(t *testing.T, args ...string) []string {
	t.Helper()
	_ = filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git") {
			return fs.SkipDir
		}
		if strings.HasSuffix(path, ".go") {
			_, err = os.Stat(path)
		}
		return err
	})
	out, err := exec.Command("go", append([]string{"list"}, args...)...).Output()
	if err != nil {
		t.Fatalf("go list %v: %v", args, err)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

// inModule is a package's path under the module, and whether it is one of the module's.
func inModule(pkg string) (string, bool) {
	if pkg == module {
		return ".", true
	}
	return strings.CutPrefix(pkg, module+"/")
}

func TestFoldersUseOnlyWhatTheyMay(t *testing.T) {
	for _, line := range goList(t, "-f", `{{.ImportPath}} {{join .Imports " "}}`, "./...") {
		fields := strings.Fields(line)
		pkg, _ := inModule(fields[0])
		from := folder(pkg)
		allowed, held := mayUse[from]
		if strings.HasPrefix(from, "extensions/") && !held {
			allowed, held = mayUse["extensions/*"], true
		}
		// Packages that only tests import (orgtest, logintest) are test code under another name.
		if !held || strings.HasSuffix(pkg, "test") {
			continue
		}
		for _, imported := range fields[1:] {
			dep, ours := inModule(imported)
			if to := folder(dep); ours && to != from && !slices.Contains(allowed, to) {
				t.Errorf("%s imports %s: %s may use only %v", pkg, dep, from, allowed)
			}
		}
	}
}

// cdrop is the client alone. It holds none of the server's code or what only a server needs, and
// SQLite only where client/agents reads the files Antigravity CLI keeps its conversations in.
func TestCdropHoldsNoServerCode(t *testing.T) {
	banned := []string{module + "/server", module + "/mods/service", module + "/web", "github.com/jackc/pgx", "cloud.google.com/go/storage"}
	for _, line := range goList(t, "-deps", "-f", `{{.ImportPath}} {{join .Imports " "}}`, "./cmd/cdrop") {
		fields := strings.Fields(line)
		if slices.ContainsFunc(banned, func(b string) bool { return strings.HasPrefix(fields[0], b) }) {
			t.Errorf("cdrop is built with %s", fields[0])
		}
		if pkg, ours := inModule(fields[0]); ours && pkg != "client/agents" && slices.Contains(fields[1:], "modernc.org/sqlite") {
			t.Errorf("%s imports SQLite, which only client/agents may", pkg)
		}
	}
}

// The core knows no extension by name: neither its code nor its tests are built with a first-party
// extension, only with the contract in extensions/sdk.
func TestCoreIsBuiltWithoutExtensions(t *testing.T) {
	core := []string{"./client/...", "./core/...", "./mods/...", "./server/...", "./cmd/cdrop", "./cmd/context-drop-server", "./cmd/context-drop-mods"}
	for _, line := range goList(t, append([]string{"-test", "-f", `{{.ImportPath}} {{join .Deps " "}}`}, core...)...) {
		fields := strings.Fields(line)
		for _, dep := range fields[1:] {
			if rel, ours := inModule(dep); ours && strings.HasPrefix(folder(rel), "extensions/") && folder(rel) != "extensions/sdk" {
				t.Errorf("%s is built with %s", fields[0], dep)
			}
		}
	}
}
