package agentapi

import (
	"os"
	"path/filepath"
	"testing"

	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

func TestHireScopeResolvesApprovedFolderButRejectsEscapingSymlinks(t *testing.T) {
	root := t.TempDir()
	approved := filepath.Join(root, "approved")
	outside := filepath.Join(root, "outside")
	for _, p := range []string{approved, outside, filepath.Join(approved, "child")} {
		requiretest.NoError(t, os.Mkdir(p, 0700))
	}
	link := filepath.Join(root, "link")
	requiretest.NoError(t, os.Symlink(approved, link))
	requiretest.NoError(t, os.Symlink(outside, filepath.Join(approved, "escape")))
	s := HireStartScope{Folders: []string{link}}
	for _, tc := range []struct {
		path string
		want bool
	}{{link, true}, {filepath.Join(link, "child"), true}, {filepath.Join(link, "escape"), false}, {outside, false}, {filepath.Join(link, "missing"), false}} {
		if got := s.Permits(tc.path); got != tc.want {
			t.Errorf("permits(%q)=%v, want %v", tc.path, got, tc.want)
		}
	}
}
