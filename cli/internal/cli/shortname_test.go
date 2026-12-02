package cli

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHelpUsesTheNameTheCLIWasRunBy(t *testing.T) {
	old := invokedAs
	t.Cleanup(func() { invokedAs = old })

	invokedAs = func() string { return "cdrop" }
	out, _, err := executeRoot(t, "list", "--help")
	if err != nil || !strings.Contains(out, "cdrop list") || strings.Contains(out, "context-drop list") {
		t.Fatalf("run as cdrop, list --help = %q (%v)", out, err)
	}

	invokedAs = func() string { return "some-wrapper" }
	out, _, err = executeRoot(t, "list", "--help")
	if err != nil || !strings.Contains(out, "context-drop list") {
		t.Fatalf("run by another name, list --help = %q (%v)", out, err)
	}
}

func TestDaemonExeNamesTheBinaryNotItsShortLink(t *testing.T) {
	old := selfExe
	t.Cleanup(func() { selfExe = old })
	dir := t.TempDir()
	bin, link := filepath.Join(dir, "context-drop"), filepath.Join(dir, "cdrop")
	if err := os.WriteFile(bin, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("context-drop", link); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return link, nil }
	if exe, err := daemonExe(); err != nil || exe != bin {
		t.Fatalf("daemonExe() = %q (%v), want %q", exe, err, bin)
	}

	// A cdrop that is some other file than the context-drop beside it keeps its own path.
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

// uninstall removes this binary, and with it the cdrop link beside it, whichever name it was run by.
// A cdrop that is some other program is not Context Drop's to remove.
func TestUninstallRemovesTheShortNameWithTheBinary(t *testing.T) {
	f, _, _ := joinedMachine(t)
	if err := os.Symlink("context-drop", f.path("bin/cdrop")); err != nil {
		t.Fatal(err)
	}
	if out, stderr, err := executeRoot(t, "uninstall", "--yes"); err != nil {
		t.Fatalf("uninstall: %v\n%s%s", err, out, stderr)
	}
	for _, file := range []string{"bin/context-drop", "bin/cdrop"} {
		if _, err := os.Lstat(f.path(file)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", file, err)
		}
	}

	// Run as cdrop, the same: the link and what it points at.
	f, _, _ = joinedMachine(t)
	if err := os.Symlink("context-drop", f.path("bin/cdrop")); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return f.path("bin/cdrop"), nil }
	if out, stderr, err := executeRoot(t, "uninstall", "--yes"); err != nil {
		t.Fatalf("uninstall as cdrop: %v\n%s%s", err, out, stderr)
	}
	for _, file := range []string{"bin/context-drop", "bin/cdrop"} {
		if _, err := os.Lstat(f.path(file)); !os.IsNotExist(err) {
			t.Errorf("run as cdrop, %s is still there: %v", file, err)
		}
	}

	// Another program named cdrop stays.
	f, _, _ = joinedMachine(t)
	if err := os.WriteFile(f.path("bin/cdrop"), []byte("someone else's cdrop"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, stderr, err := executeRoot(t, "uninstall", "--yes"); err != nil {
		t.Fatalf("uninstall beside another cdrop: %v\n%s%s", err, out, stderr)
	}
	if got, err := os.ReadFile(f.path("bin/cdrop")); err != nil || string(got) != "someone else's cdrop" {
		t.Fatalf("the other program was removed or changed: %q, %v", got, err)
	}
}

// A binary from before cdrop updates itself to one that has it, and restarts the daemon onto the new
// one. The daemon adds the short name, so the person does not have to run update a second time.
func TestTheDaemonGivesAnUpdatedBinaryItsShortName(t *testing.T) {
	old := selfExe
	t.Cleanup(func() { selfExe = old })
	dir := t.TempDir()
	bin := filepath.Join(dir, "context-drop")
	if err := os.WriteFile(bin, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	selfExe = func() (string, error) { return bin, nil }
	var logged bytes.Buffer
	giveShortName(slog.New(slog.NewTextHandler(&logged, nil)))
	if dest, err := os.Readlink(filepath.Join(dir, "cdrop")); err != nil || dest != "context-drop" {
		t.Fatalf("cdrop -> %q (%v), want a link to the binary", dest, err)
	}
	if !strings.Contains(logged.String(), "added the short name") {
		t.Fatalf("log = %q", logged.String())
	}
	// At the next login it is there already, and nothing is said.
	logged.Reset()
	giveShortName(slog.New(slog.NewTextHandler(&logged, nil)))
	if logged.Len() != 0 {
		t.Fatalf("log = %q, want nothing", logged.String())
	}
	// Another program named cdrop stays, and nothing is said.
	other := t.TempDir()
	bin = filepath.Join(other, "context-drop")
	if err := os.WriteFile(bin, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "cdrop"), []byte("someone else's"), 0o755); err != nil {
		t.Fatal(err)
	}
	giveShortName(slog.New(slog.NewTextHandler(&logged, nil)))
	if got, _ := os.ReadFile(filepath.Join(other, "cdrop")); string(got) != "someone else's" || logged.Len() != 0 {
		t.Fatalf("the other program became %q; log %q", got, logged.String())
	}
}
