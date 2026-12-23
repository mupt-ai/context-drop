package pool

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// ScanPath is where the daemon leaves the server-held sessions it found on its last scan, under the
// Context Drop home.
func ScanPath(home string) string { return filepath.Join(home, "scan.json") }

// scanFile is scan.json: when the daemon last scanned, and the sessions of server-held harnesses
// (agents.ServerHeld) it found then. Only those: a command that started such an agent claims its
// sessions from this list instead of scanning the machine itself (`cdrop codex`), and nothing else
// reads it. Failed lists the server-held harnesses whose sessions could not be read on that scan.
type scanFile struct {
	At       time.Time        `json:"at"`
	Sessions []agents.Session `json:"sessions"`
	Failed   []string         `json:"failed,omitempty"`
}

// scanMu orders the daemon's writes of scan.json: its own scans and those for reads and sends from
// other machines can overlap.
var scanMu sync.Mutex

// publishScan writes what the daemon found on a scan that began at began to scan.json while a command that started a
// server-held agent is followed (FollowProcess with that Agent): only such a command reads it. With
// none, it removes the file, so the daemon does not write it on every scan for nobody.
func publishScan(home string, idx agents.Index, began time.Time) error {
	procs, err := LoadProcesses(home)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(procs, func(p SharedProcess) bool { return p.Launcher && agents.ServerHeld(p.Agent) }) {
		if err := os.Remove(ScanPath(home)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	var failed []string
	for _, w := range idx.Warnings {
		if kind, _, ok := strings.Cut(w, ":"); ok {
			failed = append(failed, kind)
		}
	}
	return saveScan(home, idx, failed, began)
}

// saveScan writes what the daemon found on a scan that began at began, for the commands that claim
// from it (LoadScan). A scan that began before the one already written is dropped: overlapping scans
// can finish out of order, and the older list must not pass for the newer.
func saveScan(home string, idx agents.Index, failed []string, began time.Time) error {
	scanMu.Lock()
	defer scanMu.Unlock()
	if data, err := os.ReadFile(ScanPath(home)); err == nil {
		var prev scanFile
		if json.Unmarshal(data, &prev) == nil && prev.At.After(began) {
			return nil
		}
	}
	f := scanFile{At: began.UTC(), Sessions: []agents.Session{}, Failed: failed}
	for _, s := range idx.Sessions {
		if agents.ServerHeld(s.Agent) {
			f.Sessions = append(f.Sessions, s)
		}
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	path := ScanPath(home)
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// LoadScan returns the sessions of kind the daemon found on its last scan, when that scan is no older
// than maxAge and read that kind's sessions. ok is false otherwise (no daemon, one that is not
// scanning, or one from before it wrote the file): then the caller scans for itself.
func LoadScan(home, kind string, maxAge time.Duration, now time.Time) (idx agents.Index, ok bool) {
	data, err := os.ReadFile(ScanPath(home))
	if err != nil {
		return idx, false
	}
	var f scanFile
	if json.Unmarshal(data, &f) != nil || f.At.IsZero() || now.Sub(f.At) > maxAge || f.At.After(now.Add(maxAge)) {
		return idx, false
	}
	if slices.Contains(f.Failed, kind) {
		return idx, false
	}
	for _, s := range f.Sessions {
		if s.Agent == kind {
			idx.Sessions = append(idx.Sessions, s)
		}
	}
	return idx, true
}
