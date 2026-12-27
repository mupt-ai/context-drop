package pool

import (
	"context"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Where a hire may start agents on a machine: the folders its owner named, and what is checked out in them.

// CallStartsIn asks a machine where a hire starts agents on it.
const CallStartsIn = "starts_in"

// LocalStartsIn asks where the hire Origin names starts agents on this machine.
type LocalStartsIn struct {
	Origin    *Origin              `json:"origin,omitempty"`
	HireScope *AuthorizedHireStart `json:"hire_scope,omitempty"`
	Details   bool                 `json:"details,omitempty"` // inspect the granted folders on disk
}

// StartPlace is where a hire starts agents on a machine that lets it: the folders its owner
// named for it (Named), or with none named the ones the machine shares. None is a machine that lets it in
// but where it starts nothing.
type StartPlace struct {
	Folders       []string     `json:"folders"`
	Named         bool         `json:"named,omitempty"`
	FolderDetails []FolderInfo `json:"folder_details,omitempty"`
}

// FolderInfo is a live check of one start folder. Repo names its origin as owner/repo, when known.
type FolderInfo struct {
	Path     string `json:"path"`
	Exists   bool   `json:"exists"`
	Repo     string `json:"repo"`
	NoOrigin bool   `json:"no_origin,omitempty"` // confirmed absent; an empty Repo alone is inconclusive
}

// StartPlacer is a Local that says where a hire starts agents on it.
type StartPlacer interface {
	StartsIn(ctx context.Context, in LocalStartsIn) (StartPlace, error)
}

// startDir is the folder a hire's agent starts in: the one it named, which has to be one of
// the folders it was given here or below one, or with none named the first of them. A folder that leads
// out of them through a symlink is refused as the folder it leads to. A refusal's code is "folder": the
// agent is let in, so it is not the machine's list that has to change.
func (s Shared) startDir(o *Origin, dir string) (string, error) {
	name := strings.TrimPrefix(o.Machine, AgentPrefix)
	given := s.startFolders(o).Folders
	if len(given) == 0 {
		return "", Errorf("folder", "%s lets %s start agents, but has not said in which folders: its owner names them with `cdrop hire start-here %s DIR` there", s.Machine, name, name)
	}
	if dir == "" {
		return given[0], nil
	}
	only := Errorf("folder", "%s lets %s start agents only in %s, and below them", s.Machine, name, strings.Join(given, ", "))
	if !filepath.IsAbs(dir) {
		return "", only
	}
	dir = filepath.Clean(dir)
	within := func(path string) bool {
		return slices.ContainsFunc(given, func(g string) bool {
			return slices.ContainsFunc(FolderPaths(filepath.Clean(g)), func(p string) bool {
				rel, err := filepath.Rel(p, path)
				return err == nil && (rel == "." || filepath.IsLocal(rel))
			})
		})
	}
	if !within(dir) {
		return "", only
	}
	// Where it leads is what counts: a link inside a given folder may point anywhere.
	if real, err := filepath.EvalSymlinks(dir); err == nil && !within(real) {
		return "", only
	}
	return dir, nil
}

// startFolders are the folders a hire starts agents in here: the ones its owner named for it, by
// its full ID or, for the one its name made (Origin.ByName), by its machine, or with none named the ones this
// machine shares.
func (s Shared) startFolders(o *Origin) StartPlace {
	if s.StartIn != nil {
		for _, who := range []string{o.Agent, o.Machine} {
			if who == "" || who == o.Machine && !o.ByName {
				continue
			}
			if named := s.StartIn(who); len(named) > 0 {
				return StartPlace{Folders: named, Named: true}
			}
		}
	}
	out := StartPlace{Folders: []string{}}
	if s.Folders != nil {
		out.Folders = append(out.Folders, s.Folders()...)
	}
	return out
}

// StartsIn says where the hire that asks starts agents here, if this machine lets it start
// any: who may not is told no more than that.
func (s Shared) StartsIn(ctx context.Context, in LocalStartsIn) (StartPlace, error) {
	if err := s.authorizeStart(in.Origin, "start"); err != nil {
		return StartPlace{}, err
	}
	if !IsAgentMachine(in.Origin.Machine) {
		return StartPlace{}, Errorf("bad_request", "only a hire starts agents in the folders it was given")
	}
	place := s.startFolders(in.Origin)
	place.FolderDetails = in.folderDetails(ctx, place.Folders, statStartFolder)
	return place, nil
}

// A blocked filesystem syscall can outlive its request. Bound the number of workers
// across requests and return the grant list without details when they are all busy.
var folderProbeSlots = make(chan struct{}, 4)

func (in LocalStartsIn) folderDetails(ctx context.Context, paths []string, stat func(string) (FolderInfo, bool)) []FolderInfo {
	if !in.Details || len(paths) == 0 || ctx.Err() != nil {
		return nil
	}
	select {
	case folderProbeSlots <- struct{}{}:
	default:
		return nil
	}
	// The server waits five seconds for the entire reply.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// Publish each completed check so a timeout can return a snapshot even when
	// the worker is blocked inside the filesystem.
	var mu sync.Mutex
	var details []FolderInfo
	done := make(chan struct{})
	go func(paths []string) {
		defer func() { <-folderProbeSlots }()
		defer close(done)
		for _, path := range paths {
			if ctx.Err() != nil {
				return
			}
			if folder, ok := stat(path); ok {
				mu.Lock()
				details = append(details, folder)
				mu.Unlock()
			}
		}
		// Check every folder's availability before spending time on Git.
		for i, folder := range details {
			if ctx.Err() != nil {
				return
			}
			if folder.Exists {
				repo, noOrigin := startFolderRepo(ctx, folder.Path)
				mu.Lock()
				details[i].Repo, details[i].NoOrigin = repo, noOrigin
				mu.Unlock()
			}
		}
	}(slices.Clone(paths))
	select {
	case <-done:
		return details
	case <-ctx.Done():
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(details)
	}
}

func statStartFolder(path string) (FolderInfo, bool) {
	folder := FolderInfo{Path: path}
	info, err := os.Stat(path)
	if err != nil {
		return folder, errors.Is(err, fs.ErrNotExist)
	}
	folder.Exists = info.IsDir()
	return folder, true
}

// startFolderRepo returns a displayable origin, or noOrigin when absence is confirmed.
func startFolderRepo(ctx context.Context, path string) (repo string, noOrigin bool) {
	raw, missing := folderOrigin(ctx, path)
	return originRepo(raw), missing
}

func folderOrigin(ctx context.Context, path string) (string, bool) {
	if ctx.Err() != nil || !filepath.IsAbs(path) {
		return "", false
	}
	// The root is an anywhere grant, not a repo to inspect. Check the resolved path too.
	real, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.Dir(real) == real {
		return "", false
	}
	if _, err := os.Lstat(filepath.Join(real, ".git")); err != nil {
		return "", errors.Is(err, fs.ErrNotExist)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// An explicit .git accepts a worktree or submodule gitfile but does not discover a repo
	// above the granted folder. Do not let the daemon's environment redirect this lookup.
	cmd := exec.CommandContext(ctx, "git", "-C", real, "--git-dir=.git", "remote", "get-url", "origin")
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_CONFIG", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS":
			return true
		}
		return false
	})
	cmd.Env = append(cmd.Env, "LC_ALL=C")
	cmd.WaitDelay = 100 * time.Millisecond
	raw, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		return "", ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 2 &&
			strings.TrimSpace(string(exit.Stderr)) == "error: No such remote 'origin'"
	}
	return strings.TrimSpace(string(raw)), false
}

var (
	repoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	scpRepo  = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+@)?(?:[A-Za-z0-9._-]+|\[[A-Fa-f0-9:]+\]):(.+)$`)
)

// githubOrigin is used for authorization. Listing a folder can omit the host, but
// accepting a granted repository requires matching both the host and the name.
func githubOrigin(remote string) string {
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || !strings.EqualFold(u.Hostname(), "github.com") || u.RawQuery != "" || u.Fragment != "" {
			return ""
		}
		port := map[string]string{"https": "443", "ssh": "22"}[u.Scheme]
		if port == "" || u.Port() != "" && u.Port() != port {
			return ""
		}
	} else {
		host, _, ok := strings.Cut(remote, ":")
		if !ok || !strings.EqualFold(strings.TrimPrefix(host, "git@"), "github.com") {
			return ""
		}
	}
	return strings.ToLower(originRepo(remote))
}

// originRepo returns only a two-part repo name, never the host, credentials or raw URL.
func originRepo(remote string) string {
	var path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "ssh") {
			return ""
		}
		path = u.EscapedPath()
	} else {
		parts := scpRepo.FindStringSubmatch(remote)
		// A single letter before the colon can be a Windows drive, not a host.
		if parts == nil || (len(remote) >= 2 && remote[1] == ':') {
			return ""
		}
		path = parts[1]
	}
	path = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/"), ".git")
	if !repoName.MatchString(path) {
		return ""
	}
	owner, repo, _ := strings.Cut(path, "/")
	if owner == "." || owner == ".." || repo == "." || repo == ".." {
		return ""
	}
	return path
}
