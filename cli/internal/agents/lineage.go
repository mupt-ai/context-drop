package agents

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
)

// Lineage is a provider that can tell which sessions a session continues: the one it was forked
// from, or the one it replaced when its agent cleared, compacted, or resumed into a new ID.
type Lineage interface {
	// Ancestors returns those sessions' native IDs, nearest first; none for a session that began
	// from nothing, or whose record cannot be read.
	Ancestors(env *Env, s Session) []string
}

// AncestorIDs returns the IDs of the sessions s continues, nearest first, when its provider records
// them. `share` adds one session, and a fork of it opened in another terminal is a new session: this
// is how the fork is known to be the same work.
func AncestorIDs(providers []Provider, env *Env, s Session) []string {
	p, err := ProviderFor(providers, s.Agent)
	if err != nil {
		return nil
	}
	l, ok := p.(Lineage)
	if !ok {
		return nil
	}
	var ids []string
	for _, native := range l.Ancestors(env, s) {
		ids = append(ids, MakeID(s.Agent, native))
	}
	return ids
}

// Claude Code writes, near the top of a session's transcript, one "derived-from" record that lists
// the sessions it came from, oldest first, each with how ("via"): fork, clear, compact, and resume
// carry the conversation on; subprocess and launch only say what started the process. The record's
// place varies (line 3 to 137 in the transcripts looked at), so the scan reads lines until it finds
// it, and gives up after this many: a transcript that long began from nothing. Lines are counted, not
// bytes, since one early line can be megabytes (an attached image).
const claudeLineageLines = 512

// claudeLineageVia are the ways one Claude Code session continues another.
var claudeLineageVia = map[string]bool{"fork": true, "clear": true, "compact": true, "resume": true}

// claudeLineages remembers how far each transcript has been read, since the daemon asks on every scan.
// A transcript only grows, so the next scan carries on from where the last one stopped, and each
// byte is read once however long the lines are.
var claudeLineages sync.Map // path -> claudeLineage

type claudeLineage struct {
	// offset is where the next unread line starts, and lines how many came before it.
	offset int64
	lines  int
	// final is set once the record is found, or enough lines have gone by that there is none.
	final     bool
	ancestors []string
}

func (claudeProvider) Ancestors(_ *Env, s Session) []string {
	if s.Subagent || s.Transcript == "" {
		return nil
	}
	var seen claudeLineage
	if cached, ok := claudeLineages.Load(s.Transcript); ok {
		seen = cached.(claudeLineage)
	}
	if seen.final {
		return seen.ancestors
	}
	info, err := os.Stat(s.Transcript)
	if err != nil {
		return nil
	}
	switch {
	case info.Size() == seen.offset:
		return nil // nothing new since the last scan
	case info.Size() < seen.offset:
		seen = claudeLineage{} // not the file that was read before
	}
	seen = claudeLineageScan(s.Transcript, s.NativeID, seen)
	claudeLineages.Store(s.Transcript, seen)
	return seen.ancestors
}

// claudeLineageScan reads on in the transcript at path, the session own, from where seen stopped.
func claudeLineageScan(path, own string, seen claudeLineage) claudeLineage {
	f, err := os.Open(path)
	if err != nil {
		return seen
	}
	defer f.Close()
	if _, err := f.Seek(seen.offset, io.SeekStart); err != nil {
		return seen
	}
	r := bufio.NewReaderSize(f, 64<<10)
	for seen.lines < claudeLineageLines {
		// A line can be far longer than the buffer. Its start says whether it is the record, and only
		// the record is kept whole.
		var raw []byte
		candidate, length := false, 0
		for first := true; ; first = false {
			chunk, err := r.ReadSlice('\n')
			length += len(chunk)
			if first {
				candidate = bytes.Contains(chunk[:min(len(chunk), 512)], []byte(`"derived-from"`))
			}
			if candidate {
				raw = append(raw, chunk...)
			}
			if err == nil {
				break
			}
			if !errors.Is(err, bufio.ErrBufferFull) {
				// The end of the file, perhaps in the middle of a line still being written: read it
				// again from its start next time.
				return seen
			}
		}
		seen.offset += int64(length)
		seen.lines++
		if !candidate {
			continue
		}
		var record struct {
			Type     string `json:"type"`
			Sessions []struct {
				ID  string `json:"id"`
				Via string `json:"via"`
			} `json:"sessions"`
		}
		if json.Unmarshal(raw, &record) != nil || record.Type != "derived-from" {
			continue
		}
		for i := len(record.Sessions) - 1; i >= 0; i-- {
			if from := record.Sessions[i]; claudeLineageVia[from.Via] && from.ID != "" && from.ID != own {
				seen.ancestors = append(seen.ancestors, from.ID)
			}
		}
		seen.final = true
		return seen
	}
	seen.final = true
	return seen
}
