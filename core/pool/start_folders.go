package pool

import (
	"context"
)

// Where a hire may start agents on a machine: the folders its owner named, and what is checked out in them.

// CallStartsIn asks a machine where a hire starts agents on it.
const CallStartsIn = "starts_in"

// LocalStartsIn asks where the hire Origin names starts agents on this machine.
type LocalStartsIn struct {
	Origin    *Origin              `json:"origin,omitempty"`
	HireScope *AuthorizedHireStart `json:"hire_scope,omitempty"`
	Details   bool                 `json:"details,omitempty"` // inspect the granted folders on disk
}

// StartPlace is where a hire starts agents on a machine that lets it: the folders its owner
// named for it (Named), or with none named the ones the machine shares. None is a machine that lets it in
// but where it starts nothing.
type StartPlace struct {
	Folders       []string     `json:"folders"`
	Named         bool         `json:"named,omitempty"`
	FolderDetails []FolderInfo `json:"folder_details,omitempty"`
}

// FolderInfo is a live check of one start folder. Repo names its origin as owner/repo, when known.
type FolderInfo struct {
	Path     string `json:"path"`
	Exists   bool   `json:"exists"`
	Repo     string `json:"repo"`
	NoOrigin bool   `json:"no_origin,omitempty"` // confirmed absent; an empty Repo alone is inconclusive
}

// StartPlacer is a Local that says where a hire starts agents on it.
type StartPlacer interface {
	StartsIn(ctx context.Context, in LocalStartsIn) (StartPlace, error)
}
