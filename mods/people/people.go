package people

import (
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"contextdrop.dev/context-drop/modkit"
)

type Person struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Email     string    `json:"email,omitempty"`
	AvatarURL string    `json:"avatar_url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Create struct {
	Name      string `json:"name"`
	Email     string `json:"email,omitempty"`
	AvatarURL string `json:"avatar_url,omitempty"`
}

type ByID struct {
	ID string `json:"id"`
}

type Update struct {
	ID        string  `json:"id"`
	Name      *string `json:"name,omitempty"`
	Email     *string `json:"email,omitempty"`
	AvatarURL *string `json:"avatar_url,omitempty"`
}

type List struct {
	After string `json:"after,omitempty"`
	Limit *int   `json:"limit,omitempty"`
}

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
