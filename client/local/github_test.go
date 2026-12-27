package local

import (
	"os/exec"
	"testing"

	"contextdrop.dev/context-drop/core/pool"
)

func TestScopedWorktreeChecksLiveGitHubOrigin(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %s %v", b, err)
		}
	}
	git("init", "--quiet")
	git("remote", "add", "origin", "git@github.com:Octo/Docs.git")
	m := &starterStub{}
	shared := Shared{Local: m, Machine: "desk", AllowStart: []string{pool.StartOrg}, StartIn: func(string) []string { return []string{root} }}
	in := pool.LocalStart{Origin: &pool.Origin{Machine: "agent-ops", Agent: "agent-ops/pi-0000000a"}, Dir: root, AllowedRepos: []string{"octo/docs"}, StartOptions: pool.StartOptions{Worktree: &pool.WorktreeSpec{Detach: "HEAD"}}}
	if _, err := shared.Start(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	check := m.started[0].AllowRepo
	if err := check(root); err != nil {
		t.Fatal(err)
	}
	for _, remote := range []string{"https://another.example/octo/docs.git", "https://github.com/else/docs.git", "https://github.com.example/octo/docs", "https://github.com:9000/octo/docs", "file:///octo/docs"} {
		git("remote", "set-url", "origin", remote)
		if err := check(root); err == nil {
			t.Errorf("accepted %s", remote)
		}
	}
	git("remote", "remove", "origin")
	if err := check(root); err == nil {
		t.Fatal("accepted missing origin")
	}
}
