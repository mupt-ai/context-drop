package api

import "time"

// HeartbeatInterval is the recommended daemon cadence. Presence expires
// after three missed heartbeats, measured by the database clock.
const HeartbeatInterval = 30 * time.Second

// Machine is a snapshot. Online can change without another write.
type Machine struct {
	ID         string     `json:"id"`
	OwnerID    string     `json:"owner_id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
	Online     bool       `json:"online"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

type RegisterInput struct {
	Name string `json:"name"`
}
type HeartbeatInput struct{}
type ByID struct {
	ID string `json:"id"`
}
type ListInput struct {
	After string `json:"after,omitempty"`
	Limit *int   `json:"limit,omitempty"`
}
type RenameInput struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
