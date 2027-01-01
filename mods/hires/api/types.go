// Package api defines the hires relay and hosted worker protocol.
package api

import "time"

type Hire struct {
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	Owner     string `json:"owner"`
	Name      string `json:"name"`
	Model     string `json:"model"`
	Delegate  string `json:"delegate,omitempty"`
	State     string `json:"state"`
	Submitted int64  `json:"submitted"`
	Finished  int64  `json:"finished"`
}

type CreateInput struct {
	Name         string `json:"name"`
	Model        string `json:"model"`
	Instructions string `json:"instructions,omitempty"`
}

// Settings is a complete owner-only edit snapshot. An empty Instructions clears it.
type Settings struct {
	ID           string `json:"id"`
	Revision     int64  `json:"revision"`
	Name         string `json:"name"`
	Model        string `json:"model"`
	Instructions string `json:"instructions"`
}

type ByID struct {
	ID string `json:"id"`
}
type ListInput struct {
	After string `json:"after,omitempty"`
}

type DelegateInput struct {
	ID        string `json:"id"`
	Principal string `json:"principal"` // Empty revokes access.
}

type SendInput struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type HistoryInput struct {
	ID    string `json:"id"`
	After int64  `json:"after,omitempty"`
}

type Turn struct {
	Guidance string `json:"guidance,omitempty"`
	ID       string `json:"id"`
	Sequence int64  `json:"sequence"`
	Sender   string `json:"sender"`
	Text     string `json:"text"`
	Status   string `json:"status"`
	Reply    string `json:"reply,omitempty"`
}

type Memory struct {
	Revision int64  `json:"revision"`
	Text     string `json:"text"`
}

type Work struct {
	Tools        []Grant   `json:"tools,omitempty"`
	Turn         Turn      `json:"turn"`
	Model        string    `json:"model"`
	Instructions string    `json:"instructions"`
	Memory       Memory    `json:"memory"`
	Lease        string    `json:"lease"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type RenewInput struct {
	ID    string `json:"id"`
	Lease string `json:"lease"`
}

type Renewal struct {
	ExpiresAt time.Time `json:"expires_at"`
}

type FinishInput struct {
	ID     string `json:"id"`
	Lease  string `json:"lease"`
	Reply  string `json:"reply,omitempty"`
	Memory string `json:"memory,omitempty"`
	Failed bool   `json:"failed,omitempty"`
}
