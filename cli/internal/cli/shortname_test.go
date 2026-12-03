package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// An install from before the CLI was named cdrop leaves a context-drop link, and a service or harness
// set up through it is rewritten to name cdrop.
func TestDaemonExeNamesCdropNotTheOldLink(t *testing.T) {
	old := selfExe
	t.Cleanup(func() { selfExe = old })
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	bin, link := filepath.Join(dir, "cdrop"), filepath.Join(dir, "context-drop")
	if err := os.WriteFile(bin, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("cdrop", link); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return link, nil }
	if exe, err := daemonExe(); err != nil || exe != bin {
		t.Fatalf("daemonExe() = %q (%v), want %q", exe, err, bin)
	}

	// A context-drop that is some other file than cdrop keeps its own path.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte("a different build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if exe, err := daemonExe(); err != nil || exe != link {
		t.Fatalf("daemonExe() = %q (%v), want %q", exe, err, link)
	}
}

// uninstall removes this binary, and with it the context-drop link an older install left beside it,
// whichever name it was run by. A context-drop that is some other program is not Context Drop's to remove.
func TestUninstallRemovesTheOldLinkWithTheBinary(t *testing.T) {
	f, _, _ := joinedMachine(t)
	if err := os.Symlink("cdrop", f.path("bin/context-drop")); err != nil {
		t.Fatal(err)
	}
	if out, stderr, err := executeRoot(t, "uninstall", "--yes"); err != nil {
		t.Fatalf("uninstall: %v\n%s%s", err, out, stderr)
	}
	for _, file := range []string{"bin/cdrop", "bin/context-drop"} {
		if _, err := os.Lstat(f.path(file)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", file, err)
		}
	}

	// Run through the old link, the same: the link and what it points at.
	f, _, _ = joinedMachine(t)
	if err := os.Symlink("cdrop", f.path("bin/context-drop")); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return f.path("bin/context-drop"), nil }
	if out, stderr, err := executeRoot(t, "uninstall", "--yes"); err != nil {
		t.Fatalf("uninstall through the old link: %v\n%s%s", err, out, stderr)
	}
	for _, file := range []string{"bin/cdrop", "bin/context-drop"} {
		if _, err := os.Lstat(f.path(file)); !os.IsNotExist(err) {
			t.Errorf("through the old link, %s is still there: %v", file, err)
		}
	}

	// Another program named context-drop stays.
	f, _, _ = joinedMachine(t)
	if err := os.WriteFile(f.path("bin/context-drop"), []byte("someone else's"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, stderr, err := executeRoot(t, "uninstall", "--yes"); err != nil {
		t.Fatalf("uninstall beside another context-drop: %v\n%s%s", err, out, stderr)
	}
	if got, err := os.ReadFile(f.path("bin/context-drop")); err != nil || string(got) != "someone else's" {
		t.Fatalf("the other program was removed or changed: %q, %v", got, err)
	}
}
