package agents

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

// WorktreeSpec selects a new checkout, never its path. Branch alone resumes a
// branch; Branch and Base create one. Detach leaves HEAD at a commit instead.
type WorktreeSpec struct {
	Branch string `json:"branch,omitempty"`
	Base   string `json:"base,omitempty"`
	Detach string `json:"detach,omitempty"`
}

// WorktreeResult identifies the checkout a start actually created.
type WorktreeResult struct {
	Worktree    string `json:"worktree,omitempty"`
	Branch      string `json:"branch,omitempty"`
	DetachedSHA string `json:"detached_sha,omitempty"`
}

func (w WorktreeResult) Description() string {
	if w.Worktree == "" {
		return ""
	}
	if w.Branch != "" {
		return fmt.Sprintf(", worktree %s (branch %s)", w.Worktree, w.Branch)
	}
	return fmt.Sprintf(", worktree %s (detached at %s)", w.Worktree, w.DetachedSHA)
}

type checkout struct {
	WorktreeResult
	root, dir string
}

func gitAt(ctx context.Context, e *Env, dir string, args ...string) (string, error) {
	// A CLI invoked from a git hook can inherit repository selectors. -C alone
	// does not override those; fail closed instead of touching another checkout.
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_NAMESPACE"} {
		if e.Getenv(key) != "" {
			return "", fmt.Errorf("unset %s to manage a worktree", key)
		}
	}
	b, err := e.Run(ctx, nil, e.Bin("git"), append([]string{"-C", dir}, args...)...)
	return strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r"), err
}

// Validate literal names, not arbitrary rev-parse expressions. In particular
// check-ref-format --branch would expand @{-1} if given the chance.
func (s WorktreeSpec) validate(ctx context.Context, e *Env, dir string) error {
	if (s.Branch == "") == (s.Detach == "") || s.Base != "" && s.Detach != "" {
		return fmt.Errorf("worktree needs branch (with optional base) or detach, not both")
	}
	for _, v := range []string{s.Branch, s.Base, s.Detach} {
		if v == "" {
			continue
		}
		if strings.HasPrefix(v, "-") || v == "@" {
			return fmt.Errorf("invalid worktree ref %q", v)
		}
		if _, err := gitAt(ctx, e, dir, "check-ref-format", "refs/heads/"+v); err != nil {
			return fmt.Errorf("invalid worktree ref %q: %w", v, err)
		}
	}
	if s.Branch != "" {
		if _, err := gitAt(ctx, e, dir, "check-ref-format", "--branch", s.Branch); err != nil {
			return fmt.Errorf("invalid worktree branch: %w", err)
		}
	}
	return nil
}

func (s WorktreeSpec) addArgs(ctx context.Context, e *Env, root string) (before []string, ref string, err error) {
	ref = s.Base
	if s.Detach != "" {
		ref = s.Detach
	}
	if ref == "" { // No DWIM: in particular a missing branch must not be made off HEAD.
		if _, err := gitAt(ctx, e, root, "show-ref", "--verify", "--quiet", "refs/heads/"+s.Branch); err == nil {
			return nil, s.Branch, nil
		}
	}
	out, err := gitAt(ctx, e, root, "remote")
	if err != nil {
		return nil, "", err
	}
	remotes := strings.Split(out, "\n")
	remote, branch := "", ""
	if ref == "" {
		if !slices.Contains(remotes, "origin") {
			return nil, "", fmt.Errorf("no local branch %q or origin remote to fetch it from", s.Branch)
		}
		remote, branch = "origin", s.Branch
	} else {
		for _, r := range remotes {
			if r != "" && len(r) > len(remote) && strings.HasPrefix(ref, r+"/") {
				remote, branch = r, strings.TrimPrefix(ref, r+"/")
			}
		}
	}
	if remote != "" {
		// Fetch exactly this named remote branch, even with a narrow fetch refspec.
		// Full refs and -- keep names out of the option and refspec grammars.
		tracking := "refs/remotes/" + remote + "/" + branch
		if branch == "" || strings.HasPrefix(branch, "-") {
			return nil, "", fmt.Errorf("invalid remote branch %q", branch)
		}
		if _, err := gitAt(ctx, e, root, "check-ref-format", "refs/heads/"+branch); err != nil {
			return nil, "", err
		}
		if _, err := gitAt(ctx, e, root, "fetch", "--no-tags", "--no-recurse-submodules", "--", remote, "+refs/heads/"+branch+":"+tracking); err != nil {
			return nil, "", err
		}
		ref = tracking
		if s.Base == "" && s.Detach == "" {
			return []string{"--track", "-b", s.Branch}, ref, nil
		}
	}
	sha, err := gitAt(ctx, e, root, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return nil, "", err
	}
	if s.Detach != "" {
		return []string{"--detach"}, sha, nil
	}
	return []string{"-b", s.Branch}, sha, nil
}

func relativeInside(parent, path string) (string, bool) {
	rel, err := filepath.Rel(parent, path)
	return rel, err == nil && (rel == "." || filepath.IsLocal(rel))
}

// Keep the worktrees directory itself private and do not follow a replacement
// symlink at that name. ContextDropHome itself may legitimately be a symlink.
func managedDir(e *Env, create bool) (string, error) {
	home, err := filepath.Abs(e.ContextDropHome())
	if err != nil {
		return "", err
	}
	if create {
		if err := os.MkdirAll(home, 0700); err != nil {
			return "", err
		}
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	parent := filepath.Join(home, "worktrees")
	if create {
		err := os.Mkdir(parent, 0700)
		if err != nil && !os.IsExist(err) {
			return "", err
		}
		if err == nil && runtime.GOOS == "darwin" { // These checkouts are disposable. Do not index them with Spotlight.
			if marker, err := os.OpenFile(filepath.Join(parent, ".metadata_never_index"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err == nil {
				_ = marker.Close()
			}
		}
	}
	st, err := os.Lstat(parent)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s is not a worktrees directory", parent)
	}
	return parent, nil
}

// Two concurrent git worktree adds can both pass Git's branch-in-use check
// before either registers its checkout. Serialize cdrop adds (CLI and daemon,
// including starts from linked checkouts) on the common directory itself.
func lockCheckout(ctx context.Context, e *Env, root string) (*os.File, error) {
	common, err := gitAt(ctx, e, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	f, err := os.Open(common)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func createCheckout(ctx context.Context, e *Env, opts LaunchOptions) (checkout, error) {
	var w checkout
	s := opts.Worktree
	dir, err := filepath.EvalSymlinks(opts.Dir)
	if err != nil {
		return w, err
	}
	root, err := gitAt(ctx, e, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return w, fmt.Errorf("worktree requires a git checkout: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return w, err
	}
	if opts.AllowRepo != nil {
		if err := opts.AllowRepo(root); err != nil {
			return w, err
		}
	}
	rel, ok := relativeInside(root, dir)
	if !ok {
		return w, fmt.Errorf("%s is not inside git root %s", dir, root)
	}
	if err := s.validate(ctx, e, root); err != nil {
		return w, err
	}
	lock, err := lockCheckout(ctx, e, root)
	if err != nil {
		return w, err
	}
	defer lock.Close()
	flags, ref, err := s.addArgs(ctx, e, root)
	if err != nil {
		return w, err
	}
	parent, err := managedDir(e, true)
	if err != nil {
		return w, err
	}
	prefix := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, filepath.Base(root))
	if len(prefix) > 80 {
		prefix = prefix[:80]
	}
	path, err := os.MkdirTemp(parent, prefix+"-")
	if err != nil {
		return w, err
	}
	args := append([]string{"worktree", "add"}, flags...)
	args = append(args, "--", path, ref)
	w = checkout{WorktreeResult: WorktreeResult{Worktree: path, Branch: s.Branch}, root: root, dir: filepath.Join(path, rel)}
	if _, err = gitAt(ctx, e, root, args...); err != nil { // Git can register a worktree even if a checkout hook fails.
		if rm := os.Remove(path); rm != nil && !os.IsNotExist(rm) {
			err = errors.Join(err, w.rollback(e))
		}
		return checkout{}, err
	}
	if s.Detach != "" {
		w.DetachedSHA = ref
	}
	real, err := filepath.EvalSymlinks(w.dir)
	if err == nil {
		if _, ok := relativeInside(path, real); !ok {
			err = fmt.Errorf("%s leads outside the new worktree", w.dir)
		} else if st, e := os.Stat(real); e != nil || !st.IsDir() {
			err = fmt.Errorf("%s is not a directory in the new worktree", w.dir)
		}
	}
	if err != nil {
		return checkout{}, errors.Join(err, w.rollback(e))
	}
	return w, nil
}

func (w checkout) rollback(e *Env) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := removeCheckout(ctx, e, w.root, w.Worktree, false)
	return err
}

// ownedCheckout never accepts caller-supplied paths. Even a recorded path may
// since have been moved, repurposed, or replaced with a link. Check Git's own
// registration in both directions before asking it to discard anything.
func ownedCheckout(ctx context.Context, e *Env, root, path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	parent, err := managedDir(e, false)
	if err != nil {
		return false, err
	}
	rel, ok := relativeInside(parent, path)
	if !ok || rel == "." || filepath.Base(rel) != rel || !st.IsDir() || !filepath.IsAbs(root) || path != filepath.Clean(path) {
		return false, fmt.Errorf("not a managed worktree: %s", path)
	}
	dot := filepath.Join(path, ".git")
	info, err := os.Lstat(dot)
	if err != nil || !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a linked worktree", path)
	}
	common, err := gitAt(ctx, e, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return false, err
	}
	admin, err := gitAt(ctx, e, path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false, err
	}
	admins := filepath.Join(common, "worktrees")
	a, err := os.Stat(admins)
	if err != nil {
		return false, err
	}
	p, err := os.Stat(filepath.Dir(admin))
	if err != nil || !os.SameFile(a, p) {
		return false, fmt.Errorf("%s does not belong to repository %s", path, root)
	}
	back, err := os.ReadFile(filepath.Join(admin, "gitdir"))
	if err != nil {
		return false, err
	}
	link := strings.TrimSuffix(strings.TrimSuffix(string(back), "\n"), "\r")
	if !filepath.IsAbs(link) {
		link = filepath.Join(admin, link)
	}
	l, err := os.Stat(link)
	if err != nil || !os.SameFile(info, l) {
		return false, fmt.Errorf("git registration does not point back to %s", path)
	}
	return true, nil
}

// checkClean runs before claiming the journal entry or closing its pane. Git
// checks again on worktree remove: the agent could write during shutdown.
// ErrUncommitted is why an agent is not stopped along with its checkout, and ErrLeftUncommitted why the
// checkout of one that has ended already is kept.
var (
	ErrUncommitted     = errors.New("uncommitted changes")
	ErrLeftUncommitted = errors.New("uncommitted changes")
)

func checkClean(ctx context.Context, e *Env, r launchRecord, alive bool) error {
	exists, err := ownedCheckout(ctx, e, r.RepoRoot, r.Worktree)
	if !exists || err != nil {
		return err
	}
	status, err := gitAt(ctx, e, r.Worktree, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return fmt.Errorf("cannot check worktree %s for changes: %w", r.Worktree, err)
	}
	if status != "" {
		if !alive {
			return fmt.Errorf("worktree %s has %w; worktree kept. Commit or clean up its changes, or retry with force: true (--force) and worktree removal to discard them", r.Worktree, ErrLeftUncommitted)
		}
		return fmt.Errorf("worktree %s has %w; agent not stopped. Ask it to commit or clean up, or retry with force: true (--force) and worktree removal to discard them", r.Worktree, ErrUncommitted)
	}
	return nil
}

func removeCheckout(ctx context.Context, e *Env, root, path string, force bool) (string, error) {
	exists, err := ownedCheckout(ctx, e, root, path)
	if !exists || err != nil {
		return "", err
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	if _, err := gitAt(ctx, e, root, append(args, "--", path)...); err != nil {
		return "", fmt.Errorf("worktree %s kept: %w; to discard its changes manually: %s", path, err, shellJoin([]string{"git", "-C", root, "worktree", "remove", "--force", path}))
	}
	return path, nil
}
