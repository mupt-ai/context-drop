package agents

import (
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// A daemon scans every few seconds, and a machine running many Codex threads would otherwise search
// the whole session store for each thread's rollout and parse the last megabytes of every rollout on
// every scan, though an idle thread's rollout does not change between them (#168). What is read from
// a rollout is kept until the file changes.

// fileStamp is one version of a file: its size and when it was last written.
type fileStamp struct {
	size int64
	mod  time.Time
}

func stampOf(path string) (fileStamp, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, false
	}
	return fileStamp{info.Size(), info.ModTime()}, true
}

// codexRollouts is each thread's rollout, by Codex home and thread ID. Codex keeps one rollout per
// thread and appends to it when the thread is resumed, so once found it stays where it is.
var codexRollouts sync.Map

func codexRolloutPath(home, id string) string {
	key := home + "\x00" + id
	if v, ok := codexRollouts.Load(key); ok {
		path := v.(string)
		if _, err := os.Stat(path); err == nil {
			return path
		}
		codexRollouts.Delete(key)
	}
	path := codexFindRollout(home, id)
	if path != "" {
		codexRollouts.Store(key, path)
	}
	return path
}

func codexFindRollout(home, id string) string {
	for _, pattern := range []string{
		filepath.Join(home, "sessions", "*", "*", "*", "rollout-*"+id+".jsonl"),
		filepath.Join(home, "sessions", "rollout-*"+id+".jsonl"),
	} {
		matches, _ := filepath.Glob(pattern)
		if len(matches) > 0 {
			sort.Strings(matches)
			return matches[len(matches)-1]
		}
	}
	return ""
}

// codexRolloutRead is what discovery reads from one version of a rollout.
type codexRolloutRead struct {
	stamp fileStamp
	// meta is the first line's payload, nil when it could not be read.
	meta   map[string]any
	status string
	asked  time.Time
}

// codexRolloutReads is the last codexRolloutRead of each rollout, by path.
var codexRolloutReads sync.Map

// codexReadRollout reads a rollout's first line, status and first question, or returns what was read
// from it before if it has not changed since.
func codexReadRollout(path string) (meta map[string]any, status string, updated, asked time.Time) {
	stamp, ok := stampOf(path)
	if !ok {
		codexRolloutReads.Delete(path)
		return nil, agentapi.StatusUnknown, time.Time{}, time.Time{}
	}
	if v, ok := codexRolloutReads.Load(path); ok {
		if r := v.(codexRolloutRead); r.stamp == stamp {
			return r.meta, r.status, stamp.mod, r.asked
		}
	}
	r := codexRolloutRead{stamp: stamp}
	if first, err := readFirstJSONLine(path); err == nil {
		r.meta = obj(first, "payload")
	}
	r.status, _ = codexStatus(path)
	r.asked = codexFirstAsked(path)
	// Kept only when the file did not change while it was read: otherwise the next scan reads it again.
	if after, ok := stampOf(path); ok && after == stamp && r.status != agentapi.StatusUnknown {
		codexRolloutReads.Store(path, r)
	}
	return r.meta, r.status, stamp.mod, r.asked
}
