package agents

import (
	"bufio"
	"bytes"
	"encoding/json"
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
// it, within these bounds.
const (
	claudeLineageLines = 512
	claudeLineageBytes = 8 << 20
)

// claudeLineageVia are the ways one Claude Code session continues another.
var claudeLineageVia = map[string]bool{"fork": true, "clear": true, "compact": true, "resume": true}

// claudeLineages remembers each transcript's answer, since the daemon asks on every scan. An answer is
// final once the record is found or the transcript has outgrown where it could be; until then it
// holds for the transcript's size.
var claudeLineages sync.Map // path -> claudeLineage

type claudeLineage struct {
	size      int64
	final     bool
	ancestors []string
}

func (claudeProvider) Ancestors(_ *Env, s Session) []string {
	if s.Subagent || s.Transcript == "" {
		return nil
	}
	info, err := os.Stat(s.Transcript)
	if err != nil {
		return nil
	}
	if cached, ok := claudeLineages.Load(s.Transcript); ok {
		if c := cached.(claudeLineage); c.final || c.size == info.Size() {
			return c.ancestors
		}
	}
	ancestors, final := claudeAncestors(s.Transcript, s.NativeID)
	claudeLineages.Store(s.Transcript, claudeLineage{size: info.Size(), final: final, ancestors: ancestors})
	return ancestors
}

// claudeAncestors reads the derived-from record of the transcript at path, the session own. final is
// false while the transcript is still short enough that the record may yet be written.
func claudeAncestors(path, own string) (ancestors []string, final bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	read := 0
	for line := 0; line < claudeLineageLines && read < claudeLineageBytes; line++ {
		// A transcript line can be megabytes; its start says whether it is the record, and only the
		// record is kept whole.
		var raw []byte
		candidate := false
		for first := true; ; first = false {
			chunk, isPrefix, err := r.ReadLine()
			if err != nil {
				return nil, false
			}
			read += len(chunk)
			if first {
				candidate = bytes.Contains(chunk[:min(len(chunk), 512)], []byte(`"derived-from"`))
			}
			if candidate {
				raw = append(raw, chunk...)
			}
			if !isPrefix {
				break
			}
		}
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
				ancestors = append(ancestors, from.ID)
			}
		}
		return ancestors, true
	}
	return nil, true
}
