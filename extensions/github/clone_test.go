package github

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The script runs as a hire's computer would run it, from a local repository in place of GitHub.
func TestCloneScriptKeepsTheHiresWorkAndLeavesNoToken(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	run := func(dir string, env []string, name string, args ...string) string {
		cmd := exec.Command(name, args...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return string(out)
	}
	author := []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com"}
	run(root, author, "git", "init", "-q", "-b", "main", ".")
	run(root, author, "git", "commit", "-q", "--allow-empty", "-m", "first")
	script := strings.Replace(cloneScript, "GIT_ALLOW_PROTOCOL=https", "GIT_ALLOW_PROTOCOL=file", 1)
	clone := func() {
		run(home, []string{"HOME=" + home, "REPO=octo/docs", "URL=file://" + root, "TOKEN=fixture-credential"}, "sh", "-c", script)
	}
	clone()
	target := filepath.Join(home, "repos", "octo", "docs")
	if err := os.WriteFile(filepath.Join(target, "draft"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(root, author, "git", "commit", "-q", "--allow-empty", "-m", "second")
	clone()
	if got := run(target, nil, "git", "log", "-1", "--format=%s", "origin/main"); got != "second\n" {
		t.Fatalf("origin/main is at %q", got)
	}
	if got := run(target, nil, "git", "status", "--porcelain"); got != "?? draft\n" {
		t.Fatalf("the hire's work changed: %q", got)
	}
	if out, err := exec.Command("grep", "-r", "fixture-credential", home).Output(); err == nil {
		t.Fatalf("the token was left behind: %s", out)
	}
}
