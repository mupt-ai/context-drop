package migration

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	files "contextdrop.dev/context-drop/mods/files/api"
)

// Offline metadata only. Each record belongs to one native entity. A thread
// label is never used to join messages or derive participants.
type record struct {
	ID      string   `json:"id"`
	Kind    string   `json:"kind"`
	Aliases []string `json:"aliases,omitempty"`
	Thread  string   `json:"thread,omitempty"`
	Files   []string `json:"files,omitempty"`
}

type File struct {
	Name string `json:"name"`
	Data string `json:"data"`
	Size int    `json:"size"`
}

type attachment struct {
	File
	ID        string    `json:"id"`
	Owner     string    `json:"owner"`
	Recipient string    `json:"recipient"`
	Digest    string    `json:"sha256"`
	Created   time.Time `json:"created_at"`
}

func (m Message) attachments(row dm) ([]attachment, error) {
	if len(m.Files) > 4 {
		return nil, errors.New("too many attachments")
	}
	var out []attachment
	names := map[string]bool{}
	for i, f := range m.Files {
		if !label(f.Name, files.MaxNameBytes) || f.Name == "." || f.Name == ".." || strings.ContainsAny(f.Name, "/\\") || names[f.Name] ||
			f.Size < 1 || f.Size > files.MaxBytes || len(f.Data) != base64.StdEncoding.EncodedLen(f.Size) || strings.ContainsAny(f.Data, "\r\n") {
			return nil, errors.New("invalid attachment metadata")
		}
		data, err := base64.StdEncoding.Strict().DecodeString(f.Data)
		if err != nil || len(data) != f.Size {
			return nil, errors.New("invalid attachment content")
		}
		names[f.Name] = true
		out = append(out, attachment{File: f, ID: stableID("files", m.Org, fmt.Sprintf("%s/%d", m.ID, i)), Owner: row.Sender, Recipient: row.Recipient, Created: row.Created, Digest: fmt.Sprintf("%x", sha256.Sum256(data))})
	}
	return out, nil
}
