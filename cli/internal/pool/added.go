package pool

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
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

// LoadAdded reads the added agents; none when the file is not there.
func LoadAdded(home string) ([]AddedAgent, error) {
	raw, err := os.ReadFile(AddedPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var file struct {
		Agents []AddedAgent `json:"agents"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, errors.New(AddedPath(home) + ": " + err.Error())
	}
	return file.Agents, nil
}

// SaveAdded writes the added agents, dropping those that are no longer live (live reports it) and were
// added more than a month ago.
func SaveAdded(home string, list []AddedAgent, live func(id string) bool, now time.Time) error {
	kept := []AddedAgent{}
	for _, a := range list {
		if live(a.ID) || now.Sub(a.Added) < addedKeep {
			kept = append(kept, a)
		}
	}
	data, err := json.MarshalIndent(struct {
		Agents []AddedAgent `json:"agents"`
	}{kept}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	tmp := AddedPath(home) + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, AddedPath(home))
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
