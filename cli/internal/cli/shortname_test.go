package cli

import (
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
