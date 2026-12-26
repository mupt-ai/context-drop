package agents

import (
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// maxTitle is the most characters a title keeps: a tab bar has room for few.
const maxTitle = 40

// Title is what the tab, window, or block a new agent opens in is called, so that a person coming back to
// a row of them can tell which is which: the name it was started with. `cdrop start` and the start tools
// require one for a multiplexer (see Named); with none, as from a cdrop too old to require it or for an
// app thread, it is the harness and the folder it starts in, like "claude-fix-login" (a worktree's folder,
// which is named for its work). It is never made from the prompt, which may hold anything, nor from more
// of the path than the folder's own name.
func Title(kind, dir, name string) string {
	if t := cleanTitle(name); t != "" {
		return t
	}
	folder := ""
	if d := filepath.Clean(dir); dir != "" && d != filepath.Dir(d) {
		folder = cleanTitle(filepath.Base(d))
	}
	if folder == "" {
		return cleanTitle(kind)
	}
	return cleanTitle(kind + "-" + folder)
}

// Named reports whether name is one a title can be made of: a name of blanks, dashes, or invisible
// characters is none.
func Named(name string) bool { return cleanTitle(name) != "" }

// cleanTitle makes a name safe to show as a title: on one line, without control or invisible formatting
// characters (such as those that reverse the text after them), without a leading "-" that a multiplexer's
// command would read as a flag, and cut to maxTitle characters.
func cleanTitle(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case unicode.Is(unicode.Cf, r), r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, s)
	s = strings.TrimLeft(strings.Join(strings.Fields(s), " "), "- ")
	if r := []rune(s); len(r) > maxTitle {
		s = strings.TrimRight(string(r[:maxTitle-1]), " ") + "…"
	}
	return s
}

// hasFlag reports whether args hold one of flags, alone or as flag=value, before any "--" ends them.
func hasFlag(args []string, flags ...string) bool {
	if end := slices.Index(args, "--"); end >= 0 {
		args = args[:end]
	}
	return slices.ContainsFunc(args, func(a string) bool {
		return slices.ContainsFunc(flags, func(f string) bool { return a == f || strings.HasPrefix(a, f+"=") })
	})
}
