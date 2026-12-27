package hires

import (
	"strings"
)

// Metadata is computed when a key is sealed. Old keys do not need to be opened just to list them.
type keyMetadata struct {
	ModelIDs    []string `json:"model_ids,omitempty"`
	Label       string   `json:"label,omitempty"`
	LastFour    string   `json:"last_four,omitempty"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	Unchecked   bool     `json:"unchecked,omitempty"`
}

func describeKey(key string) keyMetadata {
	// Don't disclose part of a short key. Provider keys are printable ASCII.
	if len(key) < 16 {
		return keyMetadata{}
	}
	meta := keyMetadata{Fingerprint: digest(key)}
	if end := key[len(key)-4:]; strings.IndexFunc(end, func(r rune) bool { return r < 33 || r > 126 }) == -1 {
		meta.LastFour = end
	}
	return meta
}
