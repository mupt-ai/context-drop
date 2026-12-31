package api

import "time"

type Person struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Email     string    `json:"email,omitempty"`
	AvatarURL string    `json:"avatar_url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type CreateInput struct {
	SignupID  string `json:"signup_id,omitempty"` // Reserved by auth for retryable signups.
	Name      string `json:"name"`
	Email     string `json:"email,omitempty"`
	AvatarURL string `json:"avatar_url,omitempty"`

	ImportedOnly bool `json:"imported_only,omitempty"` // Require an offline import match, never insert.
}

type ByID struct {
	ID string `json:"id"`
}

type UpdateInput struct {
	ID        string  `json:"id"`
	Name      *string `json:"name,omitempty"`
	Email     *string `json:"email,omitempty"`
	AvatarURL *string `json:"avatar_url,omitempty"`
}

type ListInput struct {
	After string `json:"after,omitempty"`
	Limit *int   `json:"limit,omitempty"`
}
