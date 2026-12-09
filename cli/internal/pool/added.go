package pool

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// AddedAgent is one session on the network: one a person added by hand (`cdrop share`), or one added
// for them because it runs under something they shared (Follow). Each stands alone: a session an agent
// moved on to (/clear, /new) or forked is added beside the one it came from, and neither is taken off
// with the other.
type AddedAgent struct {
	// ID is the session's ID on this machine, like cc-49901f7f.
	ID    string    `json:"id"`
	Added time.Time `json:"added"`
}

// AddedPath is where the added agents are kept under the Context Drop home. The daemon reads it on every
// scan, so sharing an agent takes effect without restarting anything.
func AddedPath(home string) string { return filepath.Join(home, "shared.json") }

// addedKeep is how long an added session that is no longer live stays in the file: long enough to resume
// it and find it still shared.
const addedKeep = 30 * 24 * time.Hour

// loadAddedFile reads shared.json; empty when the file is not there.
func loadAddedFile(home string) (addedFile, error) {
	var f addedFile
	raw, err := os.ReadFile(AddedPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return f, errors.New(AddedPath(home) + ": " + err.Error())
	}
	return f, nil
}

// LoadAdded reads the added agents; none when the file is not there.
func LoadAdded(home string) ([]AddedAgent, error) {
	f, err := loadAddedFile(home)
	return f.Agents, err
}

// SharedProcess is a running agent whose sessions are shared: one a person shared, kept so that the
// session it holds next (Claude Code's /clear starts one, with a new ID) is shared too.
type SharedProcess struct {
	PID int `json:"pid"`
	// Started is when the process started, so a later process given the same PID is not taken for it.
	Started time.Time `json:"started"`
	Added   time.Time `json:"added"`
	// Session is the added session the process holds, or held last.
	Session string `json:"session,omitempty"`
	// Launcher marks a command that started an agent itself (FollowProcess), not an agent: what is
	// shared is the agent it started, the nearest session running under it.
	Launcher bool `json:"launcher,omitempty"`
	// Agent is the harness a launcher started (agents.Codex, ...). The daemon publishes its scan for
	// a launcher of a server-held harness (publishScan).
	Agent string `json:"agent,omitempty"`
}

// RemovedAgent is a session a person took off the network. It is kept so that nothing puts the session
// back by itself: a fork of a shared session is shared, unless someone said this one is not.
type RemovedAgent struct {
	ID      string    `json:"id"`
	Removed time.Time `json:"removed"`
}

// AddedFolder is a folder a person shared by hand (`cdrop share DIR`): every agent working in it, or
// below it, is on the network while it is.
type AddedFolder struct {
	// Path is absolute.
	Path  string    `json:"path"`
	Added time.Time `json:"added"`
}

// addedFile is shared.json: the sessions a person added, the processes that hold them, the sessions a
// person took off, and the folders a person shared.
type addedFile struct {
	Agents    []AddedAgent    `json:"agents"`
	Processes []SharedProcess `json:"processes,omitempty"`
	Removed   []RemovedAgent  `json:"removed,omitempty"`
	// Stopped are processes a person stopped following while they run (`unshare`): a command that
	// started an agent does not follow itself again (FollowProcess). Each is forgotten once it ends.
	Stopped []SharedProcess `json:"stopped,omitempty"`
	Folders []AddedFolder   `json:"folders,omitempty"`
	// Starts are the folders each persistent agent may start agents in, by the name the machine's list
	// of who may start agents knows it by (agent-NAME): absolute paths, "/" for anywhere.
	Starts map[string][]string `json:"starts,omitempty"`
	// StartArgs are the persistent agents, by the same names, that may give the agents they start here
	// arguments of their own (`cdrop agent start-here NAME --args`).
	StartArgs []string `json:"start_args,omitempty"`
}

// updateAdded changes shared.json under its lock, so the daemon (which adds the sessions shared
// processes take up) and a `share` or `unshare` never write over each other. fn reports whether it
// changed anything.
func updateAdded(home string, fn func(f *addedFile) bool) error {
	var f addedFile
	return agents.UpdateJSON(AddedPath(home), &f, func() (bool, error) {
		changed := fn(&f)
		if f.Agents == nil {
			f.Agents = []AddedAgent{}
		}
		return changed, nil
	})
}

// SaveAdded adds sessions to the added ones, as SaveShared does for a change that only adds.
func SaveAdded(home string, list []AddedAgent, live func(id string) bool, now time.Time) error {
	return SaveShared(home, live, now, SharedChange{Add: list})
}

// SharedChange is what a `share` or `unshare` changes in shared.json.
type SharedChange struct {
	// Add are sessions to add. One that is already added stays as it is.
	Add []AddedAgent
	// Remove are sessions to take off, each by itself, and RemoveAll takes off every one. What is taken off is remembered, so nothing adds it back.
	Remove    []string
	RemoveAll bool
	// Follow are processes to start following, and Unfollow picks the ones to stop following.
	Follow   []SharedProcess
	Unfollow func(SharedProcess) bool
	// Stop are processes to stop following for as long as they run, whether followed now or not.
	Stop []SharedProcess
	// KeepRemoved makes an Add yield to a person's choice: a session taken off is not added, and nothing
	// is added when a session in Beside was taken off. Without it an Add puts a session back on the
	// network, as sharing one by hand does. A command that adds sessions by itself (the launcher) sets
	// it, with the session its agent was on in Beside, so an `unshare` that lands as it adds is not undone.
	KeepRemoved bool
	Beside      []string
	// RemovedSince, with KeepRemoved, limits it to removals made at or after this time: an older one is
	// from before the command began, and does not stop it adding a session.
	RemovedSince time.Time
	// Folders, when set, are the folders the machine shares from now on, as absolute paths.
	Folders *[]string
}

// SaveShared applies a change to shared.json as the file is when it is written, under its lock. A
// command reads the file, asks a person, and writes some time later; the daemon adds sessions in
// between (Follow), and those must not be written away with a list that was read before them. It is
// one write, so the daemon never sees a session taken off while something still says to add it.
//
// It also drops added sessions that are no longer live (live reports it) and were added more than a
// month ago.
func SaveShared(home string, live func(id string) bool, now time.Time, change SharedChange) error {
	return updateAdded(home, func(f *addedFile) bool {
		gone := map[string]bool{}
		for _, id := range change.Remove {
			gone[id] = true
		}
		if change.RemoveAll {
			for _, a := range f.Agents {
				gone[a.ID] = true
			}
		}
		f.Agents = slices.DeleteFunc(f.Agents, func(a AddedAgent) bool { return gone[a.ID] })
		back := map[string]bool{}
		for _, a := range change.Add {
			if change.KeepRemoved && slices.ContainsFunc(f.Removed, func(r RemovedAgent) bool {
				return !r.Removed.Before(change.RemovedSince) && (r.ID == a.ID || slices.Contains(change.Beside, r.ID))
			}) {
				continue
			}
			back[a.ID] = true
			if slices.ContainsFunc(f.Agents, func(have AddedAgent) bool { return have.ID == a.ID }) {
				continue
			}
			if a.Added.IsZero() {
				a.Added = now
			}
			f.Agents = append(f.Agents, a)
		}
		f.Agents = slices.DeleteFunc(f.Agents, func(a AddedAgent) bool { return !live(a.ID) && now.Sub(a.Added) >= addedKeep })

		f.Processes = slices.DeleteFunc(f.Processes, func(p SharedProcess) bool {
			return change.RemoveAll || gone[p.Session] || (change.Unfollow != nil && change.Unfollow(p)) ||
				slices.ContainsFunc(change.Stop, func(q SharedProcess) bool { return sameProcess(p, q.PID, q.Started) })
		})
		for _, p := range change.Stop {
			if !slices.ContainsFunc(f.Stopped, func(q SharedProcess) bool { return sameProcess(q, p.PID, p.Started) }) {
				f.Stopped = append(f.Stopped, p)
			}
		}
		for _, p := range change.Follow {
			if !slices.ContainsFunc(f.Processes, func(q SharedProcess) bool { return sameProcess(q, p.PID, p.Started) }) {
				f.Processes = append(f.Processes, p)
			}
		}

		// A session taken off is remembered as long as an added one is; added again, it is forgotten.
		f.Removed = slices.DeleteFunc(f.Removed, func(r RemovedAgent) bool {
			return back[r.ID] || gone[r.ID] || (!live(r.ID) && now.Sub(r.Removed) >= addedKeep)
		})
		ids := make([]string, 0, len(gone))
		for id := range gone {
			if !back[id] {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		for _, id := range ids {
			f.Removed = append(f.Removed, RemovedAgent{ID: id, Removed: now})
		}
		if change.Folders != nil {
			f.Folders = keepFolders(f.Folders, *change.Folders, now)
		}
		return true
	})
}

// LoadRemoved reads the sessions a person took off the network; none when the file is not there.
func LoadRemoved(home string) ([]RemovedAgent, error) {
	f, err := loadAddedFile(home)
	return f.Removed, err
}

// keepFolders is the folder list for these paths: one that was shared already keeps when it was.
func keepFolders(have []AddedFolder, paths []string, now time.Time) []AddedFolder {
	var out []AddedFolder
	for _, path := range paths {
		path = filepath.Clean(path)
		if slices.ContainsFunc(out, func(f AddedFolder) bool { return f.Path == path }) {
			continue
		}
		folder := AddedFolder{Path: path, Added: now.UTC()}
		if i := slices.IndexFunc(have, func(f AddedFolder) bool { return f.Path == path }); i >= 0 {
			folder = have[i]
		}
		out = append(out, folder)
	}
	return out
}

// LoadFolders reads the folders a person shared; none when the file is not there.
func LoadFolders(home string) ([]AddedFolder, error) {
	f, err := loadAddedFile(home)
	return f.Folders, err
}

// SetFolders makes these the folders the machine shares, leaving everything else in the file as it is.
func SetFolders(home string, paths []string, now time.Time) error {
	return updateAdded(home, func(f *addedFile) bool {
		kept := keepFolders(f.Folders, paths, now)
		if slices.Equal(kept, f.Folders) {
			return false
		}
		f.Folders = kept
		return true
	})
}

// StartFolders returns the folders a persistent agent may start agents in on this machine, as its owner
// named them (`cdrop agent start-here NAME DIR`). Like the shared folders it is read every time, so naming
// one takes effect at once.
func StartFolders(home string) func(who string) []string {
	return func(who string) []string {
		f, _ := loadAddedFile(home)
		return f.Starts[who]
	}
}

// SetStartFolders names the folders a persistent agent may start agents in; none forgets them.
func SetStartFolders(home, who string, paths []string) error {
	return updateAdded(home, func(f *addedFile) bool {
		if slices.Equal(f.Starts[who], paths) {
			return false
		}
		if len(paths) == 0 {
			delete(f.Starts, who)
			return true
		}
		if f.Starts == nil {
			f.Starts = map[string][]string{}
		}
		f.Starts[who] = slices.Clone(paths)
		return true
	})
}

// StartArgs is the StartArgs of a Shared: whether a persistent agent may give the agents it starts on
// this machine arguments of their own. It is read every time, like StartFolders.
func StartArgs(home string) func(who string) bool {
	return func(who string) bool {
		f, _ := loadAddedFile(home)
		return slices.Contains(f.StartArgs, who)
	}
}

// SetStartArgs lets a persistent agent give the agents it starts here arguments of their own, or with on
// false stops it.
func SetStartArgs(home, who string, on bool) error {
	return updateAdded(home, func(f *addedFile) bool {
		if slices.Contains(f.StartArgs, who) == on {
			return false
		}
		if on {
			f.StartArgs = append(f.StartArgs, who)
		} else {
			f.StartArgs = slices.DeleteFunc(f.StartArgs, func(w string) bool { return w == who })
		}
		return true
	})
}

// AddedFolders is the Folders of a Shared that reads the file each time it is asked, so sharing a
// folder takes effect without restarting anything. Each folder is given with the path its symlinks
// lead to, since an agent reports the one it was started in. A file that cannot be read shares none.
func AddedFolders(home string) func() []string {
	return func() []string {
		list, _ := LoadFolders(home)
		var dirs []string
		for _, f := range list {
			dirs = append(dirs, FolderPaths(f.Path)...)
		}
		return dirs
	}
}

// FolderPaths is a shared folder's path, and the one its symlinks lead to when that differs.
func FolderPaths(path string) []string {
	paths := []string{path}
	if real, err := filepath.EvalSymlinks(path); err == nil && real != path {
		paths = append(paths, real)
	}
	return paths
}

// LoadProcesses reads the processes whose sessions are shared; none when the file is not there.
func LoadProcesses(home string) ([]SharedProcess, error) {
	f, err := loadAddedFile(home)
	return f.Processes, err
}

// ErrStopped is FollowProcess's answer for a process a person stopped following (`unshare`); the
// error is a *StoppedError, which names the session taken off.
var ErrStopped = errors.New("a session of this process was taken off the network")

// StoppedError is ErrStopped with the session whose `unshare` stopped following the process, when
// it was recorded.
type StoppedError struct{ Session string }

func (e *StoppedError) Error() string {
	if e.Session == "" {
		return ErrStopped.Error()
	}
	return e.Session + " was taken off the network"
}

func (e *StoppedError) Is(target error) bool { return target == ErrStopped }

// FollowProcess starts following one process, leaving everything else in the file as it is: for a
// command that starts an agent itself, before the agent has a session to add. The process is that
// command's own, a launcher, and the agent it starts is shared. A process a person stopped following
// is not followed again: ErrStopped.
func FollowProcess(home string, p SharedProcess) error {
	p.Launcher = true
	var stopped *StoppedError
	err := updateAdded(home, func(f *addedFile) bool {
		if i := slices.IndexFunc(f.Stopped, func(q SharedProcess) bool { return sameProcess(q, p.PID, p.Started) }); i >= 0 {
			stopped = &StoppedError{Session: f.Stopped[i].Session}
			return false
		}
		if slices.ContainsFunc(f.Processes, func(q SharedProcess) bool { return sameProcess(q, p.PID, p.Started) }) {
			return false
		}
		f.Processes = append(f.Processes, p)
		return true
	})
	if err == nil && stopped != nil {
		return stopped
	}
	return err
}

// sameProcess reports whether p is the process with this PID and start time. A start time that was
// never read matches any.
func sameProcess(p SharedProcess, pid int, started time.Time) bool {
	return p.PID == pid && (p.Started.IsZero() || started.IsZero() || p.Started.Equal(started))
}

// AddedIDs is the Added of a Shared that reads the file each time it is asked. A file that cannot be
// read shares nothing more.
func AddedIDs(home string) func() []string {
	return func() []string {
		list, _ := LoadAdded(home)
		ids := make([]string, len(list))
		for i, a := range list {
			ids[i] = a.ID
		}
		return ids
	}
}
