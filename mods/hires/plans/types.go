// Package plans owns server-side personal model credentials. The host must bind
// owner to an authenticated direct human for management calls, and to the
// verified hire owner for gateway calls. Never accept an owner from request JSON.
package plans

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Errors deliberately exclude provider output, credentials, paths and causes.
var (
	ErrInvalid     = errors.New("invalid personal plan request")
	ErrUnavailable = errors.New("personal plan unavailable")
	ErrNotFound    = errors.New("personal plan not found")
	ErrBusy        = errors.New("personal plan connection limit reached")
)

type Provider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Account struct {
	ID       string   `json:"id"`
	Provider string   `json:"provider"`
	Label    string   `json:"label"`
	Models   []string `json:"models"`
}

type Catalog struct {
	Providers []Provider `json:"providers"`
	Accounts  []Account  `json:"accounts"`
}

type Challenge struct {
	Attempt  string `json:"attempt"`
	URL      string `json:"url"`
	Code     string `json:"code"`
	Interval int    `json:"interval"` // seconds
}

type Progress struct {
	Status   string `json:"status"`
	Interval int    `json:"interval"` // seconds; zero when connected
}

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

var (
	uuidPattern     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	providerPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	modelPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,85}$`)
)

func plain(s string, max int) bool {
	if len(s) == 0 || len(s) > max || !utf8.ValidString(s) || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func parseModel(alias string) (id, model string, ok bool) {
	if len(alias) > 128 || !strings.HasPrefix(alias, "plan:") {
		return "", "", false
	}
	id, model, ok = strings.Cut(alias[5:], ":")
	return id, model, ok && uuidPattern.MatchString(id) && modelPattern.MatchString(model)
}

func validModels(models []string) bool {
	if len(models) > 256 {
		return false
	}
	seen := make(map[string]bool, len(models))
	for _, model := range models {
		if !modelPattern.MatchString(model) || seen[model] {
			return false
		}
		seen[model] = true
	}
	return true
}

func hasModel(account record, model string) bool {
	for _, candidate := range account.Models {
		if candidate == model {
			return true
		}
	}
	return false
}
