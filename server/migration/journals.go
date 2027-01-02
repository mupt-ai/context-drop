package migration

import (
	"fmt"
	"regexp"
	"strings"
)

// Journal is a reviewed projection of one legacy scoped log. Keep the entire
// selection together so even a later import cannot rebind or extend it silently.
type Journal struct {
	Org        string         `json:"org"`
	Session    string         `json:"session"`
	SourceName string         `json:"source_name"`
	Scope      string         `json:"scope"`
	Principal  string         `json:"principal"`
	Entries    []JournalEntry `json:"entries"`
}

type JournalEntry struct {
	Seq  int64  `json:"seq"`
	ID   string `json:"id"`
	Text string `json:"text"`
}

type archivedJournal struct {
	Journal
	HireID string `json:"hire_id"`
	Person string `json:"person"`
}

var entryID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
var scopeID = regexp.MustCompile("^[0-9a-f]{64}$")

func (m *Manifest) journals(principals map[string]string) ([]archivedJournal, error) {
	sources := map[string]string{}
	for _, h := range m.Domains.Hires {
		sources[h.Session] = h.SourceName
	}
	var rows []archivedJournal
	seen := map[[2]string]bool{}
	for i, j := range m.Domains.Journals {
		key := [2]string{j.Session, j.Scope}
		if j.Org != m.Org || !scopeID.MatchString(j.Scope) || seen[key] ||
			!label(j.SourceName, 256) || strings.Contains(j.SourceName, "/") || sources[j.Session] != j.SourceName ||
			principals[j.Principal] == "" || len(j.Entries) == 0 {
			return nil, fmt.Errorf("journals row %d: invalid or duplicate scoped mapping", i+1)
		}
		seen[key] = true
		ids := map[string]bool{}
		var last int64
		for k, e := range j.Entries {
			if e.Seq <= last || !entryID.MatchString(e.ID) || ids[e.ID] || strings.TrimSpace(e.Text) == "" || len(e.Text) > 65536 || strings.ContainsRune(e.Text, 0) {
				return nil, fmt.Errorf("journals row %d entry %d: invalid sequence, ID or text", i+1, k+1)
			}
			ids[e.ID] = true
			last = e.Seq
		}
		rows = append(rows, archivedJournal{Journal: j, HireID: stableID("hires", m.Org, j.Session), Person: principals[j.Principal]})
	}
	return rows, nil
}
