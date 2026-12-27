package pool

import (
	"os"
	"path/filepath"
	"testing"

	"contextdrop.dev/context-drop/internal/require"
)

func TestHireScopeResolvesApprovedFolderButRejectsEscapingSymlinks(t *testing.T) {
	root := t.TempDir()
	approved := filepath.Join(root, "approved")
	outside := filepath.Join(root, "outside")
	for _, p := range []string{approved, outside, filepath.Join(approved, "child")} {
		require.NoError(t, os.Mkdir(p, 0700))
	}
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(approved, link))
	require.NoError(t, os.Symlink(outside, filepath.Join(approved, "escape")))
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
