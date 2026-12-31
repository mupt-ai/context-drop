package migration

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	groups "contextdrop.dev/context-drop/mods/groups/api"
)

type Excluded struct {
	Groups     int `json:"groups"`
	Messages   int `json:"messages"`
	Hires      int `json:"hires"`
	LogEntries int `json:"hire_log_entries"`
}

// Missing counts must never be reported as zero exclusions.
func (e *Excluded) UnmarshalJSON(data []byte) error {
	type counts Excluded
	c := counts{Groups: -1, Messages: -1, Hires: -1, LogEntries: -1}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil || c.Groups < 0 || c.Messages < 0 || c.Hires < 0 || c.LogEntries < 0 {
		return errors.New("invalid exclusion counts")
	}
	*e = Excluded(c)
	return nil
}

type Group struct {
	Org     string   `json:"org"`
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Owner   string   `json:"owner"`
	Members []string `json:"members"`
}
type Hire struct {
	Org          string `json:"org"`
	Session      string `json:"session"`
	Name         string `json:"name"`
	Owner        string `json:"owner"`
	Model        string `json:"model"`
	Instructions string `json:"instructions"`
	Memory       string `json:"memory"`
}
type Message struct {
	Org       string `json:"org"`
	ID        string `json:"id"`
	Sender    string `json:"sender"`
	Recipient string `json:"recipient"`
	Body      string `json:"body"`
	At        int64  `json:"at"`
	ReadAt    int64  `json:"read_at"`
}

var (
	groupID   = regexp.MustCompile("^group_[a-f0-9]{24}$")
	sessionID = regexp.MustCompile("^pi-[a-f0-9]{8}$")
	messageID = regexp.MustCompile("^[a-f0-9]{40}$")
)

func label(s string, max int) bool {
	return s != "" && len(s) <= max && s == strings.TrimSpace(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

type dm struct {
	ID        string     `json:"id"`
	Sender    string     `json:"sender"`
	Recipient string     `json:"recipient"`
	Body      string     `json:"body"`
	Created   time.Time  `json:"created_at"`
	Read      *time.Time `json:"read_at"`
}

// Resolve every principal against this snapshot, never against a target name.
func (m *Manifest) batches() ([]batch, error) {
	people, err := m.profiles()
	if err != nil {
		return nil, err
	}
	principals := map[string]string{}
	for i, u := range m.Domains.People {
		principals[u.ID] = "person:" + people[i].ID
	}
	seen := map[string]bool{}
	var rosters []groups.Group
	for i, g := range m.Domains.Groups {
		owner := principals[g.Owner]
		if g.Org != m.Org || !groupID.MatchString(g.ID) || seen[g.ID] || !label(g.Name, 128) ||
			owner == "" || !slices.Contains(g.Members, g.Owner) || len(g.Members) > groups.MaxMembers {
			return nil, fmt.Errorf("groups row %d: require unique group and explicit member owner", i+1)
		}
		seen[g.ID] = true
		members := make([]string, len(g.Members))
		for j, id := range g.Members {
			members[j] = principals[id]
		}
		slices.Sort(members)
		if members[0] == "" || len(slices.Compact(members)) != len(members) {
			return nil, fmt.Errorf("groups row %d: unknown or duplicate member", i+1)
		}
		rosters = append(rosters, groups.Group{ID: stableID("groups", m.Org, g.ID), Name: g.Name, Owner: owner, Members: members})
	}
	var workers []Hire
	for i, h := range m.Domains.Hires {
		if h.Org != m.Org || !sessionID.MatchString(h.Session) || seen[h.Session] ||
			principals[h.Owner] == "" || !label(h.Name, 256) || !label(h.Model, 256) ||
			len(h.Instructions) > 16384 || len(h.Memory) > 65536 || strings.ContainsRune(h.Instructions+h.Memory, 0) {
			return nil, fmt.Errorf("hires row %d: invalid hire, owner, model or memory", i+1)
		}
		seen[h.Session] = true
		h.Owner = principals[h.Owner]
		h.Session = stableID("hires", m.Org, h.Session)
		workers = append(workers, h)
	}
	var history []dm
	for i, msg := range m.Domains.Messages {
		if msg.Org != m.Org || !messageID.MatchString(msg.ID) || seen[msg.ID] ||
			principals[msg.Sender] == "" || principals[msg.Recipient] == "" ||
			strings.TrimSpace(msg.Body) == "" || len(msg.Body) > 8192 || strings.ContainsRune(msg.Body, 0) ||
			msg.At <= 0 || msg.At > 253402300799999 || msg.ReadAt > 253402300799999 ||
			(msg.ReadAt != 0 && msg.ReadAt < msg.At) {
			return nil, fmt.Errorf("messages row %d: invalid direct message", i+1)
		}
		seen[msg.ID] = true
		row := dm{ID: stableID("messages", m.Org, msg.ID), Sender: principals[msg.Sender], Recipient: principals[msg.Recipient], Body: msg.Body, Created: time.UnixMilli(msg.At).UTC()}
		if msg.ReadAt != 0 {
			at := time.UnixMilli(msg.ReadAt).UTC()
			row.Read = &at
		}
		history = append(history, row)
	}
	return makeBatches(people, rosters, workers, history)
}
