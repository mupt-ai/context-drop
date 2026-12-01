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

// AddedAgent is one session a person put on the network by hand (`context-drop share`).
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
}

// addedFile is shared.json: the sessions a person added, and the processes that hold them.
type addedFile struct {
	Agents    []AddedAgent    `json:"agents"`
	Processes []SharedProcess `json:"processes,omitempty"`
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

// SaveAdded writes the added agents, dropping those that are no longer live (live reports it) and were
// added more than a month ago. The processes being followed stay as they are.
func SaveAdded(home string, list []AddedAgent, live func(id string) bool, now time.Time) error {
	return SaveShared(home, list, live, now, nil, nil)
}

// SaveShared is SaveAdded for a command that also changes which processes are followed: it stops
// following those drop picks and starts following those in follow. It is one write, so the daemon
// never sees a session taken off the network with its process still followed, and puts it back.
func SaveShared(home string, list []AddedAgent, live func(id string) bool, now time.Time, follow []SharedProcess, drop func(SharedProcess) bool) error {
	kept := []AddedAgent{}
	for _, a := range list {
		if live(a.ID) || now.Sub(a.Added) < addedKeep {
			kept = append(kept, a)
		}
	}
	return updateAdded(home, func(f *addedFile) bool {
		f.Agents = kept
		if drop != nil {
			f.Processes = slices.DeleteFunc(f.Processes, drop)
		}
		for _, p := range follow {
			if !slices.ContainsFunc(f.Processes, func(q SharedProcess) bool { return sameProcess(q, p.PID, p.Started) }) {
				f.Processes = append(f.Processes, p)
			}
		}
		return true
	})
}

// LoadProcesses reads the processes whose sessions are shared; none when the file is not there.
func LoadProcesses(home string) ([]SharedProcess, error) {
	f, err := loadAddedFile(home)
	return f.Processes, err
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
