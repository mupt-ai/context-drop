package pool

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHireScopeResolvesApprovedFolderButRejectsEscapingSymlinks(t *testing.T) {
	root := t.TempDir()
	approved := filepath.Join(root, "approved")
	outside := filepath.Join(root, "outside")
	for _, p := range []string{approved, outside, filepath.Join(approved, "child")} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(approved, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(approved, "escape")); err != nil {
		t.Fatal(err)
	}
	s := HireStartScope{Folders: []string{link}}
	for _, tc := range []struct {
		path string
		want bool
	}{{link, true}, {filepath.Join(link, "child"), true}, {filepath.Join(link, "escape"), false}, {outside, false}, {filepath.Join(link, "missing"), false}} {
		if got := s.permits(tc.path); got != tc.want {
			t.Errorf("permits(%q)=%v, want %v", tc.path, got, tc.want)
		}
	}
}
