package people

import (
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/people/api"
)

// Preserve the original implementation package's exported types.
type Person = api.Person
type Create = api.CreateInput
type Update = api.UpdateInput
type List = api.ListInput
type ByID = api.ByID

var uuid = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func invalid(msg string) error { return &modkit.Error{Code: "invalid_input", Message: msg} }

func normalize(name, email, avatar *string) error {
	if name != nil {
		*name = strings.TrimSpace(*name)
		if *name == "" || len(*name) > 256 || strings.ContainsFunc(*name, unicode.IsControl) {
			return invalid("expected a display name of 1 to 256 bytes")
		}
	}
	if email != nil {
		*email = strings.ToLower(strings.TrimSpace(*email))
		if *email != "" {
			a, err := mail.ParseAddress(*email)
			if err != nil || a.Address != *email || len(*email) > 254 {
				return invalid("expected an email address")
			}
		}
	}
	if avatar != nil {
		*avatar = strings.TrimSpace(*avatar)
		if *avatar != "" {
			u, err := url.Parse(*avatar)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || len(*avatar) > 2048 {
				return invalid("expected an HTTP or HTTPS avatar URL")
			}
		}
	}
	return nil
}
