// Package mods defines the types, stateless token signing/verification, ModsClient interface, and
// remote HTTP client shared by the CLI, org server, and mods service.
package mods

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// CoreCapabilities are the built-in capabilities any org server supports.
// Extension capabilities are supplied by the org server's extension registry at deploy time.
var CoreCapabilities = []string{"list", "read", "send", "call", "kv"}

const (
	// StoreLimit is the most one mod may store in an org, in bytes of keys and values: one that runs away
	// leaves room for the org's others.
	StoreLimit = 50 << 20
	// OrgStoreLimit is the most all of an org's mods may store together.
	OrgStoreLimit = 100 << 20
	// ValueLimit is the largest single value; anything bigger is a file, not a mod's data.
	ValueLimit = 1 << 20
)

// Reserved are names no mod can take: `cdrop claude` and the rest start that agent, and a
// built-in command always wins over a mod, so a mod by one of these names could never be run by it.
var Reserved = []string{"claude", "codex", "pi", "opencode", "agy"}

var (
	// ErrNotFound means the org has no such mod.
	ErrNotFound = errors.New("no such mod")
	nameRE      = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
)

// ValidName reports whether name can name a mod.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// Panel gives a mod a console page with an explicit run button.
type Panel struct {
	Title string `json:"title"`
}

// Meta is what a mod says about itself.
type Meta struct {
	Plugin      bool              `json:"plugin,omitempty"`
	Revoked     bool              `json:"revoked,omitempty"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Panel       *Panel            `json:"panel,omitempty"`
	Input       json.RawMessage   `json:"input"`
	Can         []string          `json:"can"`
	Requires    map[string]string `json:"requires,omitempty"`
}

// Mod is a deployed mod. Deploying again replaces it.
type Mod struct {
	Meta
	Author   string    `json:"author"`
	Deployed time.Time `json:"deployed"`
}

// GrantVersion scopes plugin callbacks to this deployment. Legacy mods keep
// their existing capability intersection across legacy-to-legacy updates.
func (m Mod) GrantVersion() string {
	if m.Plugin || m.Panel != nil {
		return m.Deployed.Format(time.RFC3339Nano)
	}
	return ""
}

// Summary is one row of `cdrop mods`.
type Summary struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Panel       *Panel            `json:"panel,omitempty"`
	Can         []string          `json:"can"`
	Requires    map[string]string `json:"requires,omitempty"`
	Input       json.RawMessage   `json:"input"`
	Author      string            `json:"author"`
	Deployed    time.Time         `json:"deployed"`
	Stored      int64             `json:"stored"` // bytes in its key-value store
}

// Version is one source a mod has run, and who deployed it when.
type Version struct {
	Author   string    `json:"author"`
	Deployed time.Time `json:"deployed"`
	Source   string    `json:"source"`
}

// Usage is how often a mod has been called: every run counts, and Failed the ones that errored.
type Usage struct {
	Calls      int64     `json:"calls"`
	Failed     int64     `json:"failed"`
	LastCalled time.Time `json:"last_called"`
}

// Detail is a mod with its source, for the owners who approve what runs.
type Detail struct {
	Summary
	Source string `json:"source"`
	Usage
}

// History is one mod with every source it has run: what a page shows to say what changed.
type History struct {
	Detail
	Versions []Version `json:"versions"`
}

// Caller is who a mod call is for.
type Caller struct {
	PanelVersion  string   `json:"-"`
	OriginHost    string   `json:"-"`
	OriginMachine string   `json:"-"`
	BlockedCaps   []string `json:"-"`
	Kind          string   `json:"kind"` // "machine", "agent", "mod", or "person"
	Machine       string   `json:"machine,omitempty"`
	Agent         string   `json:"agent,omitempty"`
	Mod           string   `json:"mod,omitempty"`
	Person        string   `json:"person,omitempty"` // their ID, for a call with their API key
}

// Grant is what a running mod's token allows.
type Grant struct {
	Version       string
	CallID        string
	InstanceID    string
	Expires       time.Time
	OriginHost    string
	OriginMachine string
	Org           string
	Mod           string
	Can           map[string]bool
	Depth         int
}

// Error is a failure with a code the API returns as is.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

// Errorf creates a structured mod API error.
func Errorf(code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Check validates a mod's metadata against allowed capabilities. When allowed is nil, only
// CoreCapabilities are permitted.
func Check(m Meta, allowed []string) error {
	if !ValidName(m.Name) {
		return Errorf("bad_request", "mod name %q: use lowercase letters, digits, and dashes, starting with a letter", m.Name)
	}
	if slices.Contains(Reserved, m.Name) {
		return Errorf("bad_request", "a mod can't be called %s: `cdrop %s` starts that agent. Give it another name.", m.Name, m.Name)
	}
	if m.Panel != nil {
		title := m.Panel.Title
		if title == "" || title != strings.TrimSpace(title) || utf8.RuneCountInString(title) > 80 ||
			strings.IndexFunc(title, unicode.IsControl) >= 0 || strings.ContainsAny(title, "\u2028\u2029") {
			return Errorf("bad_request", "panel title must be a single trimmed line of 1 to 80 characters")
		}
		// The console runs a panel with {}.
		var schema struct {
			Type     string   `json:"type"`
			Required []string `json:"required"`
		}
		if json.Unmarshal(m.Input, &schema) != nil || schema.Type != "object" || len(schema.Required) != 0 {
			return Errorf("bad_request", "panel input must be an object with no required fields")
		}
	}
	if allowed == nil {
		allowed = CoreCapabilities
	}
	for _, c := range m.Can {
		if !slices.Contains(allowed, c) {
			return Errorf("bad_request", "unknown capability %q (use %s)", c, strings.Join(allowed, ", "))
		}
	}
	return nil
}
