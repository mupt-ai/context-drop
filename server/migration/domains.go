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
	SourceName         string   `json:"source_name,omitempty"`
	Aliases            []string `json:"aliases,omitempty"`
	Org                string   `json:"org"`
	Session            string   `json:"session"`
	Name               string   `json:"name"`
	Owner              string   `json:"owner"`
	Model              string   `json:"model"`
	Instructions       string   `json:"instructions"`
	Memory             string   `json:"memory"`
	ApproveEmptyMemory bool     `json:"approve_empty_memory,omitempty"`
}
type Message struct {
	ReplyTo   string `json:"reply_to,omitempty"`
	Thread    string `json:"thread,omitempty"`
	Files     []File `json:"files,omitempty"`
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
	Parent    string     `json:"parent_id,omitempty"`
	Depth     int        `json:"depth"`
	Replies   int        `json:"replies"`
	Limit     int        `json:"reply_limit"`
	Kind      string     `json:"kind"`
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
	var archive []record
	principals := map[string]string{}
	for i, u := range m.Domains.People {
		if u.Alias != "" {
			if m.Version != 2 || !label(u.Alias, 256) {
				return nil, fmt.Errorf("people row %d: invalid alias", i+1)
			}
			archive = append(archive, record{ID: people[i].ID, Kind: "person", Aliases: []string{u.Alias}})
		}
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
		if (strings.TrimSpace(h.Memory) == "") != h.ApproveEmptyMemory || (h.ApproveEmptyMemory && h.Memory != "") {
			return nil, fmt.Errorf("hire row %d: provide a reviewed summary or explicitly approve empty memory", i+1)
		}
		seen[h.Session] = true
		h.Owner = principals[h.Owner]
		h.Session = stableID("hires", m.Org, h.Session)
		if len(h.Aliases) > 0 {
			names := map[string]bool{strings.ToLower(h.Name): true}
			for _, a := range h.Aliases {
				k := strings.ToLower(a)
				if !label(a, 256) || names[k] {
					return nil, fmt.Errorf("hires row %d: invalid alias", i+1)
				}
				names[k] = true
			}
			archive = append(archive, record{ID: h.Session, Kind: "hire", Aliases: h.Aliases})
		}
		workers = append(workers, h)
	}
	var history []dm
	var attachments []attachment
	indices := map[string]int{}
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
		row.Kind, row.Limit = "send", 1
		if msg.ReplyTo != "" {
			j, ok := indices[msg.ReplyTo]
			if !ok {
				return nil, fmt.Errorf("messages row %d: require earlier parent", i+1)
			}
			parent := &history[j]
			if parent.Sender != row.Recipient || parent.Recipient != row.Sender || parent.Created.After(row.Created) || parent.Depth >= 16 || parent.Replies >= 16 || m.Domains.Messages[j].Thread != msg.Thread {
				return nil, fmt.Errorf("messages row %d: invalid reply scope or limit", i+1)
			}
			parent.Replies++
			parent.Limit = parent.Replies
			row.Parent, row.Depth, row.Kind = parent.ID, parent.Depth+1, "reply"
			if row.Depth == 16 {
				row.Limit = 0
			}
		}
		if msg.Thread != "" || len(msg.Files) > 0 {
			if msg.Thread != "" && !label(msg.Thread, 256) {
				return nil, fmt.Errorf("messages row %d: invalid thread", i+1)
			}
			rec := record{ID: row.ID, Kind: "message", Thread: msg.Thread}
			files, err := msg.attachments(row)
			if err != nil {
				return nil, fmt.Errorf("messages row %d: %w", i+1, err)
			}
			for _, f := range files {
				rec.Files = append(rec.Files, f.ID)
			}
			attachments = append(attachments, files...)
			archive = append(archive, rec)
		}
		indices[msg.ID] = len(history)
		history = append(history, row)
	}
	journals, err := m.journals(principals)
	if err != nil {
		return nil, err
	}
	return makeBatches(people, rosters, workers, history, attachments, archive, journals)
}
