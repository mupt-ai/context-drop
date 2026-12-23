package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Real git, local-only remotes, temp homes and a scripted multiplexer.
type treeFixture struct {
	*fakeHost
	repo string
}

func treeRepo(t *testing.T) treeFixture {
	t.Helper()
	h := muxHost(t)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	f := treeFixture{h, t.TempDir()}
	prev := h.respond
	h.respond = func(a []string) ([]byte, error) {
		if a[0] == "git" {
			return execRunner(t.Context(), nil, "git", a[1:]...)
		}
		return prev(a)
	}
	f.git(t, f.repo, "init", "-b", "main")
	if err := os.Mkdir(filepath.Join(f.repo, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repo, "sub", "file"), []byte("tracked"), 0600); err != nil {
		t.Fatal(err)
	}
	f.git(t, f.repo, "add", "sub")
	f.git(t, f.repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "init")
	return f
}
func (f treeFixture) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitAt(t.Context(), f.env(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func (f treeFixture) make(t *testing.T, s WorktreeSpec) checkout {
	t.Helper()
	w, err := createCheckout(t.Context(), f.env(), LaunchOptions{Dir: filepath.Join(f.repo, "sub"), Worktree: &s})
	if err != nil {
		t.Fatal(err)
	}
	return w
}
func (f treeFixture) remove(t *testing.T, w checkout, force bool) {
	t.Helper()
	if got, err := removeCheckout(t.Context(), f.env(), w.root, w.Worktree, force); err != nil || got != w.Worktree {
		t.Fatalf("remove %q = %q, %v", w.Worktree, got, err)
	}
}

func TestWorktreeLocalModesAndRemoval(t *testing.T) {
	f := treeRepo(t)
	head := f.git(t, f.repo, "rev-parse", "HEAD")
	w := f.make(t, WorktreeSpec{Branch: "track/one", Base: "HEAD"})
	if w.dir != filepath.Join(w.Worktree, "sub") || f.git(t, w.dir, "branch", "--show-current") != "track/one" {
		t.Fatalf("wrong checkout: %+v", w)
	}
	if _, err := createCheckout(t.Context(), f.env(), LaunchOptions{Dir: f.repo, Worktree: &WorktreeSpec{Branch: "track/one"}}); err == nil {
		t.Fatal("branch already checked out")
	}
	f.remove(t, w, false)
	w = f.make(t, WorktreeSpec{Branch: "track/one"})
	if err := os.WriteFile(filepath.Join(w.dir, "untracked"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := removeCheckout(t.Context(), f.env(), w.root, w.Worktree, false)
	if err == nil || !strings.Contains(err.Error(), shellJoin([]string{"git", "-C", w.root, "worktree", "remove", "--force", w.Worktree})) {
		t.Fatalf("missing recovery instructions: %v", err)
	}
	f.remove(t, w, true)
	if path, err := removeCheckout(t.Context(), f.env(), w.root, w.Worktree, true); err != nil || path != "" {
		t.Fatalf("missing checkout: %s %v", path, err)
	}
	w = f.make(t, WorktreeSpec{Detach: head})
	if w.DetachedSHA != head || f.git(t, w.dir, "branch", "--show-current") != "" {
		t.Fatal(w)
	}
	f.remove(t, w, false)
	for _, cmd := range f.commands {
		if slices.Contains(cmd, "fetch") {
			t.Fatalf("unexpected fetch: %v", cmd)
		}
	}
}
func TestWorktreeRemoteTrackingAndRefresh(t *testing.T) {
	f := treeRepo(t)
	up := t.TempDir()
	f.git(t, up, "clone", "--bare", f.repo, ".")
	f.git(t, f.repo, "remote", "add", "origin", up)
	f.git(t, up, "branch", "track/new", "main")
	w := f.make(t, WorktreeSpec{Branch: "track/new"})
	if got := f.git(t, w.dir, "rev-parse", "--abbrev-ref", "@{u}"); got != "origin/track/new" {
		t.Fatal(got)
	}
	f.remove(t, w, false)
	f.git(t, f.repo, "remote", "add", "team", up)
	w = f.make(t, WorktreeSpec{Detach: "team/main"})
	if w.DetachedSHA != f.git(t, up, "rev-parse", "main") {
		t.Fatal(w)
	}
	f.remove(t, w, false)
	w = f.make(t, WorktreeSpec{Branch: "fresh", Base: "team/main"})
	f.remove(t, w, false)
	f.git(t, up, "branch", "-D", "track/new")
	if _, err := createCheckout(t.Context(), f.env(), LaunchOptions{Dir: f.repo, Worktree: &WorktreeSpec{Detach: "origin/track/new"}}); err == nil {
		t.Fatal("used stale tracking ref after fetch failed")
	}
}
func TestInvalidWorktreeNeverOpensPane(t *testing.T) {
	f := treeRepo(t)
	for _, s := range []WorktreeSpec{{}, {Base: "main"}, {Branch: "new", Detach: "main"}, {Base: "main", Detach: "main"}, {Branch: "--orphan"}, {Branch: "@{-1}"}, {Branch: "x:y"}, {Detach: "-x"}, {Detach: "not-a-ref"}, {Branch: "main"}, {Branch: "new"}} {
		if _, err := Launch(t.Context(), newEnvFor(f.fakeHost), []Provider{claudeProvider{}}, LaunchOptions{Kind: Claude, Dir: f.repo, Mux: MuxTmux, Worktree: &s}); err == nil {
			t.Fatalf("accepted %+v", s)
		}
	}
	if _, err := createCheckout(t.Context(), f.env(), LaunchOptions{Dir: t.TempDir(), Worktree: &WorktreeSpec{Detach: "HEAD"}}); err == nil {
		t.Fatal("non-repo accepted")
	}
	for _, cmd := range f.commands {
		if slices.Contains(cmd, "new-window") {
			t.Fatalf("pane opened: %v", cmd)
		}
	}
	if got := f.git(t, f.repo, "worktree", "list", "--porcelain"); strings.Count(got, "worktree ") != 1 {
		t.Fatal(got)
	}
}

func TestWorktreeRemovalRejectsReplacementAndForeignCheckout(t *testing.T) {
	f := treeRepo(t)
	w := f.make(t, WorktreeSpec{Detach: "HEAD"})
	other := t.TempDir()
	f.git(t, other, "clone", f.repo, ".")
	f.git(t, other, "worktree", "add", "--detach", filepath.Join(other, "linked"), "HEAD")
	reject := func(root, path string) {
		t.Helper()
		if _, err := removeCheckout(t.Context(), f.env(), root, path, true); err == nil {
			t.Fatalf("accepted root=%q path=%q", root, path)
		}
	}
	reject(w.root, f.repo)
	reject(other, w.Worktree)
	saved := w.Worktree + ".moved"
	if err := os.Rename(w.Worktree, saved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(saved, w.Worktree); err != nil {
		t.Fatal(err)
	}
	reject(w.root, w.Worktree)
	if err := os.Remove(w.Worktree); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(w.Worktree, 0700); err != nil {
		t.Fatal(err)
	}
	reject(w.root, w.Worktree)
	reject(w.root, saved)
}
func TestParallelDetachedWorktrees(t *testing.T) {
	f := treeRepo(t)
	var wg sync.WaitGroup
	paths := make(chan string, 6)
	for range 6 {
		wg.Go(func() {
			w, err := createCheckout(t.Context(), f.env(), LaunchOptions{Dir: f.repo, Worktree: &WorktreeSpec{Detach: "main"}})
			if err != nil {
				t.Error(err)
				return
			}
			paths <- w.Worktree
		})
	}
	wg.Wait()
	close(paths)
	seen := map[string]bool{}
	for path := range paths {
		if seen[path] {
			t.Fatal(path)
		}
		seen[path] = true
	}
	if len(seen) != 6 {
		t.Fatal(seen)
	}
}

func TestWorktreePaneFailureAndPendingOwnership(t *testing.T) {
	for _, tc := range []string{"partial pane", "journal error", "pending", "registered"} {
		t.Run(tc, func(t *testing.T) {
			f := treeRepo(t)
			var paneDir string
			closed, failClose := false, false
			prev := f.respond
			f.respond = func(a []string) ([]byte, error) {
				switch {
				case a[0] == "tmux" && a[1] == "new-window":
					paneDir = a[slices.Index(a, "-c")+1]
					if tc == "registered" {
						f.procs[10] = Process{PID: 10, TTY: "/dev/ttys010", Command: "claude", Start: time.Now()}
						f.write(".claude/sessions/10.json", fmt.Sprintf(`{"pid":10,"sessionId":"new","cwd":%q,"status":"idle"}`, paneDir))
					}
					return []byte("%3\n"), nil
				case a[0] == "herdr" && a[1] == "tab" && a[2] == "create":
					paneDir = a[slices.Index(a, "--cwd")+1]
					return []byte(`{"result":{"root_pane":{"pane_id":"w1:p2"}}}`), nil
				case a[0] == "herdr" && a[1] == "pane" && a[2] == "run":
					return nil, errors.New("launch failed")
				case a[0] == "herdr" && a[1] == "pane" && a[2] == "close" || a[0] == "tmux" && a[1] == "kill-pane":
					if failClose {
						return nil, errors.New("close failed")
					}
					closed = true
					return nil, nil
				}
				return prev(a)
			}
			o := LaunchOptions{Kind: Claude, Dir: filepath.Join(f.repo, "sub"), Mux: MuxTmux, Worktree: &WorktreeSpec{Detach: "HEAD"}}
			if tc == "partial pane" {
				o.Mux = MuxHerdr
			}
			if tc == "journal error" {
				f.write(".context-drop/launched.json", "malformed")
			}
			if tc == "registered" {
				o.Interval = time.Millisecond
				o.Timeout = 80 * time.Millisecond
			}
			res, err := Launch(t.Context(), newEnvFor(f.fakeHost), []Provider{claudeProvider{}}, o)
			if tc == "partial pane" || tc == "journal error" {
				if err == nil || !closed || paneDir == "" {
					t.Fatalf("not rolled back: %+v %v closed=%t", res, err, closed)
				}
				if _, err := os.Stat(filepath.Dir(paneDir)); !os.IsNotExist(err) {
					t.Fatal("still present", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var records []launchRecord
			b, err := os.ReadFile(f.env().launchesPath())
			if err != nil || json.Unmarshal(b, &records) != nil || len(records) != 1 || records[0].Worktree != res.Worktree || records[0].RepoRoot == "" {
				t.Fatalf("journal %s: %v", b, err)
			}
			s := res.Session
			if tc == "registered" {
				if !res.Registered || records[0].Session != s.ID {
					t.Fatal(res)
				}
			} else {
				s = Session{ID: "late", Agent: Claude, PID: 10, TTY: "/dev/ttys010", Cwd: paneDir}
				mismatch := s
				mismatch.TTY = "wrong"
				p, alive := f.env().Alive(t.Context(), s.PID)
				if _, ok, err := f.env().takeLaunch(t.Context(), mismatch, StopOptions{}, p, alive); ok || err != nil {
					t.Fatal("cwd alone claimed pending record", err)
				}
				mismatch = s
				mismatch.Cwd = f.repo
				if _, ok, err := f.env().takeLaunch(t.Context(), mismatch, StopOptions{}, p, alive); ok || err != nil {
					t.Fatal("pane alone claimed pending record", err)
				}
			}
			if err := os.WriteFile(filepath.Join(paneDir, "unsaved"), []byte("mine"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Stop(t.Context(), f.env(), s, StopOptions{RemoveWorktree: true}); err == nil || !strings.Contains(err.Error(), "uncommitted changes") || closed {
				t.Fatalf("dirty stop: closed=%v, %v", closed, err)
			}
			after, err := os.ReadFile(f.env().launchesPath())
			if err != nil || string(after) != string(b) {
				t.Fatal("dirty refusal consumed or rewrote the record")
			}
			failClose = true
			if _, err := Stop(t.Context(), f.env(), s, StopOptions{RemoveWorktree: true, Force: true}); err == nil {
				t.Fatal("expected close failure")
			}
			failClose = false
			action, err := Stop(t.Context(), f.env(), s, StopOptions{RemoveWorktree: true, Force: true})
			if err != nil || !closed || action.record.Worktree != records[0].Worktree || action.record.Pane != "" {
				t.Fatalf("retry lost record: %+v, %v", action, err)
			}
			if _, err := action.FinishWorktree(t.Context(), f.env(), true, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestConcurrentWorktreeStartsCannotShareABranch(t *testing.T) {
	f := treeRepo(t)
	f.git(t, f.repo, "branch", "busy")
	start := make(chan struct{})
	results := make(chan error, 6)
	for range cap(results) {
		go func() {
			<-start
			e := f.env()
			e.Run = execRunner // No fake-host mutex serializing git.
			_, err := createCheckout(t.Context(), e, LaunchOptions{Dir: f.repo, Worktree: &WorktreeSpec{Branch: "busy"}})
			results <- err
		}()
	}
	close(start)
	var successes int
	for range cap(results) {
		if err := <-results; err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("%d agents took the same branch", successes)
	}
}

func TestWorktreeMovedSubdirCannotEscape(t *testing.T) {
	f := treeRepo(t)
	f.git(t, f.repo, "switch", "-c", "link")
	f.git(t, f.repo, "rm", "-r", "sub")
	if err := os.Symlink(t.TempDir(), filepath.Join(f.repo, "sub")); err != nil {
		t.Fatal(err)
	}
	f.git(t, f.repo, "add", "sub")
	f.git(t, f.repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "link")
	f.git(t, f.repo, "switch", "main")
	_, err := createCheckout(t.Context(), f.env(), LaunchOptions{Dir: filepath.Join(f.repo, "sub"), Worktree: &WorktreeSpec{Detach: "link"}})
	if err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatal(err)
	}
	if list := f.git(t, f.repo, "worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Fatal(list)
	}
}

func TestManagedDirectoryMarker(t *testing.T) {
	e := newFakeHost(t).env()
	parent, err := managedDir(e, true)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(parent, ".metadata_never_index")
	st, err := os.Stat(marker)
	if runtime.GOOS != "darwin" {
		if !os.IsNotExist(err) {
			t.Fatalf("unexpected marker: %v", err)
		}
		return
	}
	if err != nil || st.Size() != 0 || !st.Mode().IsRegular() {
		t.Fatalf("marker: %v %v", st, err)
	}
	if _, err := removeCheckout(t.Context(), e, "/unused", marker, true); err == nil {
		t.Fatal("treated Spotlight marker as a worktree")
	}
}

func TestStopExitedMuseWorktree(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		t.Run(fmt.Sprintf("dirty=%t", dirty), func(t *testing.T) {
			f := treeRepo(t)
			e := f.env()
			w := f.make(t, WorktreeSpec{Detach: "HEAD"})
			s := Session{ID: "mu-test", Agent: Muse}
			r := launchRecord{Session: s.ID, Agent: Muse, PID: 44, Started: time.Now(), At: time.Now(),
				Mux: MuxTmux, Pane: "%3", RepoRoot: w.root, Worktree: w.Worktree}
			if err := e.saveLaunch(r); err != nil {
				t.Fatal(err)
			}
			e.Signal = func(pid int, sig syscall.Signal) error {
				t.Fatalf("unexpected signal %s to %d", sig, pid)
				return nil
			}
			readJournal := func() string {
				t.Helper()
				b, err := os.ReadFile(e.launchesPath())
				if err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(string(b))
			}
			before := readJournal()
			opts := StopOptions{RemoveWorktree: true}
			if dirty {
				unsaved := filepath.Join(w.Worktree, "unsaved")
				if err := os.WriteFile(unsaved, []byte("edit"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := Stop(t.Context(), e, s, opts); err == nil || !strings.Contains(err.Error(), "uncommitted changes; worktree kept") || readJournal() != before {
					t.Fatalf("dirty stop: %v, journal = %s", err, readJournal())
				}
				if got, err := os.ReadFile(unsaved); err != nil || string(got) != "edit" {
					t.Fatalf("dirty file after refusal = %q, %v", got, err)
				}
				opts.Force = true
			}
			action, err := Stop(t.Context(), e, s, opts)
			if err != nil || !action.Exited || action.record.PID != r.PID || action.record.Pane != "" {
				t.Fatalf("stop = %+v, %v", action, err)
			}
			if path, err := action.FinishWorktree(t.Context(), e, true, opts.Force); err != nil || path != w.Worktree {
				t.Fatalf("remove = %q, %v", path, err)
			}
			if _, err := os.Stat(w.Worktree); !os.IsNotExist(err) || readJournal() != "[]" {
				t.Fatalf("after removal: stat = %v, journal = %s", err, readJournal())
			}
			for _, cmd := range f.commands {
				if slices.Contains(cmd, "kill-pane") {
					t.Fatalf("unexpected pane close: %v", cmd)
				}
			}
		})
	}
}

func TestMuseWorktreeNeedsProofOfExit(t *testing.T) {
	s := Session{ID: "mu-test", Agent: Muse}
	start := time.Now()
	r := launchRecord{Session: s.ID, Agent: Muse, PID: 42, Started: start, At: start, Worktree: "/managed/worktree"}
	for _, tc := range []struct {
		name    string
		current Process
		scanErr error
		exited  bool
	}{
		{name: "still alive", current: Process{PID: 42, Start: start}},
		{name: "unknown start", current: Process{PID: 42}},
		{name: "scan failed", scanErr: errors.New("process table unavailable")},
		{name: "pid reused", current: Process{PID: 42, Start: start.Add(time.Hour)}, exited: true},
		{name: "gone", exited: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newFakeHost(t).env()
			// Discovery cached an empty table. Stop must still check the current process.
			_, _ = e.Procs(t.Context())
			if err := e.saveLaunch(r); err != nil {
				t.Fatal(err)
			}
			e.Processes = func(context.Context) (map[int]Process, error) {
				return map[int]Process{tc.current.PID: tc.current}, tc.scanErr
			}
			action, err := Stop(t.Context(), e, s, StopOptions{RemoveWorktree: true, Force: true})
			if (err == nil) != tc.exited || action.Exited != tc.exited || (tc.scanErr != nil && !errors.Is(err, tc.scanErr)) {
				t.Fatalf("stop = %+v, %v", action, err)
			}
			// A live stop can see the same PID-zero listing in its subsequent discovery scan.
			scan := &Env{Processes: e.Processes}
			ended, err := (StopAction{record: r}).Ended(t.Context(), scan, Index{Sessions: []Session{s}}, s.ID)
			if ended != tc.exited || !errors.Is(err, tc.scanErr) {
				t.Fatalf("ended = %t, %v", ended, err)
			}
		})
	}
}
