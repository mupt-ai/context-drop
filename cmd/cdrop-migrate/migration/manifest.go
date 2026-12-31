// Package migration imports an offline, single-organization legacy snapshot.
package migration

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	people "contextdrop.dev/context-drop/mods/people/api"
)

const maxBytes = 8 << 20

// Manifest v2 adds reviewed, organization-scoped records.
type Manifest struct {
	Version  int       `json:"version"`
	Org      string    `json:"org"`
	Excluded *Excluded `json:"excluded,omitzero"`
	Domains  struct {
		Journals []Journal `json:"journals,omitzero"`
		People   []Member  `json:"people"`
		Groups   []Group   `json:"groups,omitzero"`
		Messages []Message `json:"messages,omitzero"`
		Hires    []Hire    `json:"hires,omitzero"`
	} `json:"domains"`
}

type Member struct {
	Alias     string    `json:"alias,omitempty"`
	Org       string    `json:"org"`
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"created_at"`
}

var userID = regexp.MustCompile("^u_[0-9a-f]{24}$")

// PersonID returns the bare directory UUID. Use "person:"+id for a principal.
// UUIDv8 with a domain-separated SHA-256 payload, framed by the org length.
func PersonID(org, legacyID string) string {
	return stableID("people", org, legacyID)
}

func stableID(domain, org, legacyID string) string {
	b := sha256.Sum256([]byte(fmt.Sprintf("cdrop/%s/v1/%d:%s%s", domain, len(org), org, legacyID)))
	b[6] = b[6]&15 | 0x80
	b[8] = b[8]&63 | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// encoding/json otherwise silently merges duplicate fields, even across domains.
func uniqueKeys(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			k, err := d.Token()
			if err != nil {
				return err
			}
			// Field names are ASCII. Reject Unicode aliases that encoding/json
			// would fold onto an existing field, such as long s and ASCII s.
			if strings.ContainsFunc(k.(string), func(r rune) bool { return r > unicode.MaxASCII }) {
				return errors.New("non-ASCII field")
			}
			key := strings.ToLower(k.(string))
			if seen[key] {
				return errors.New("duplicate field")
			}
			seen[key] = true
		}
		if err := uniqueKeys(d); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

func parse(r io.Reader, org string) (*Manifest, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil || len(data) > maxBytes || !utf8.Valid(data) || uniqueKeys(json.NewDecoder(bytes.NewReader(data))) != nil {
		return nil, errors.New("invalid, duplicate-key or oversized manifest")
	}
	var m Manifest
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&m) != nil || d.Decode(new(any)) != io.EOF || (m.Version != 1 && m.Version != 2) || len(m.Domains.People) == 0 {
		return nil, errors.New("expected one v1 or v2 manifest with nonempty people and no unsupported fields")
	}
	if org == "" || strings.TrimSpace(org) != org || strings.ContainsFunc(org, unicode.IsControl) || org != m.Org {
		return nil, errors.New("manifest must match explicit org")
	}
	if m.Version == 1 && (m.Domains.Journals != nil || m.Excluded != nil || m.Domains.Groups != nil || m.Domains.Messages != nil || m.Domains.Hires != nil) {
		return nil, errors.New("additional domains require v2")
	}
	if m.Version == 2 && (m.Excluded == nil || m.Domains.Groups == nil ||
		m.Domains.Messages == nil || m.Domains.Hires == nil) {
		return nil, errors.New("v2 requires all domain arrays and exclusion counts")
	}
	return &m, nil
}

func (m *Manifest) profiles() ([]people.Person, error) {
	org := m.Org
	seen := map[string]bool{}
	rows := make([]people.Person, 0, len(m.Domains.People))
	for i, u := range m.Domains.People {
		name := strings.TrimSpace(u.Name)
		email := strings.ToLower(strings.TrimSpace(u.Email))
		addr, err := mail.ParseAddress(email)
		if u.Org != org || !userID.MatchString(u.ID) || name == "" || len(name) > 256 || strings.ContainsFunc(name, unicode.IsControl) ||
			err != nil || addr.Address != email || len(email) > 254 || u.CreatedAt.IsZero() {
			return nil, fmt.Errorf("people row %d: invalid membership or profile", i+1)
		}
		id := PersonID(org, u.ID)
		if seen[id] || seen[email] {
			return nil, fmt.Errorf("people row %d: duplicate ID or email", i+1)
		}
		seen[id], seen[email] = true, true
		at := u.CreatedAt.UTC().Truncate(time.Microsecond)
		rows = append(rows, people.Person{ID: id, Name: name, Email: email, CreatedAt: at, UpdatedAt: at})
	}
	return rows, nil
}
