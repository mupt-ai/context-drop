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

// Manifest contains only the projected users joined to org_members.
type Manifest struct {
	Version int    `json:"version"`
	Org     string `json:"org"`
	Domains struct {
		People []Member `json:"people"`
	} `json:"domains"`
}

type Member struct {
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
	b := sha256.Sum256([]byte(fmt.Sprintf("cdrop/people/v1/%d:%s%s", len(org), org, legacyID)))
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

func profiles(r io.Reader, org string) ([]people.Person, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil || len(data) > maxBytes || !utf8.Valid(data) || uniqueKeys(json.NewDecoder(bytes.NewReader(data))) != nil {
		return nil, errors.New("invalid, duplicate-key or oversized manifest")
	}
	var m Manifest
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&m) != nil || d.Decode(new(any)) != io.EOF || m.Version != 1 || len(m.Domains.People) == 0 {
		return nil, errors.New("expected one v1 manifest with nonempty people and no unsupported fields")
	}
	if org == "" || strings.TrimSpace(org) != org || strings.ContainsFunc(org, unicode.IsControl) || org != m.Org {
		return nil, errors.New("manifest must match explicit org")
	}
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
