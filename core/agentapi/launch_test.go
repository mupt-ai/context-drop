package agentapi

import (
	"strings"
	"testing"
)

func TestTitle(t *testing.T) {
	long := strings.Repeat("ü", maxTitle+5)
	cases := []struct{ name, kind, dir, given, want string }{
		{"a given name wins", Claude, "/home/a/code/billing", "Fix login redirect", "Fix login redirect"},
		{"with none, the harness and the folder", Codex, "/home/a/.worktrees/fix-login", "", "codex-fix-login"},
		{"a name of blanks is none", Pi, "/home/a/code/billing/", " \t\n", "pi-billing"},
		{"the root has no folder name", Claude, "/", "", "claude"},
		{"on one line", Claude, "/x", "fix\r\nthe\tlogin", "fix the login"},
		{"no control or invisible characters", Claude, "/x", "a\x1b]0;pwned\x07b\u202ec\u200bd\x00", "a ]0;pwned bcd"},
		{"no leading dash, which reads as a flag", Claude, "/x", "--help me", "help me"},
		{"shell characters are only text", Claude, "/x", "$(rm -rf ~); `id` | x", "$(rm -rf ~); `id` | x"},
		{"cut by characters, not bytes", Claude, "/x", long, strings.Repeat("ü", maxTitle-1) + "…"},
		{"a folder with no safe name left", Claude, "/x/\x1b", "", "claude"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Title(c.kind, c.dir, c.given); got != c.want {
				t.Errorf("Title(%q, %q, %q) = %q, want %q", c.kind, c.dir, c.given, got, c.want)
			}
		})
	}
}
