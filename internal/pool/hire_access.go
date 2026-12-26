package pool

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
)

// Dedicated RPCs: an older daemon must not ignore an owner-approved scope and fall back to a
// broader legacy allowlist. Only the organization server relays these methods.
const (
	CallHireStart    = "hire_start"
	CallHireStartsIn = "hire_starts_in"
	CallHireSessions = "hire_sessions"
)

// HireStartScope is the owner-approved launch scope attached by the server, not by a caller.
type HireStartScope struct {
	Folders    []string `json:"folders"`
	AllFolders bool     `json:"all_folders"`
	Args       bool     `json:"args"`
}

// AuthorizedHireStart is relayed only to the daemon holding the targeted joined credential.
// A delayed RPC must not apply to a different computer that joins under the same name.
type AuthorizedHireStart struct {
	HireStartScope
	TargetCredentialHash string `json:"target_credential_hash"`
}

func (s HireStartScope) Validate() bool {
	if s.AllFolders {
		return len(s.Folders) == 0
	}
	if len(s.Folders) == 0 || len(s.Folders) > 32 {
		return false
	}
	for _, p := range s.Folders {
		if len(p) > 1024 || !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" || strings.ContainsAny(p, "\x00\n\r") {
			return false
		}
	}
	return true
}

func (s HireStartScope) permits(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	if s.AllFolders {
		return true
	}
	within := func(path string) bool {
		return slices.ContainsFunc(s.Folders, func(folder string) bool {
			rel, err := filepath.Rel(folder, path)
			return err == nil && (rel == "." || filepath.IsLocal(rel))
		})
	}
	if !within(path) {
		return false
	}
	// Fail closed, including for a missing directory. A symlink can lead out of an approved folder.
	real, err := filepath.EvalSymlinks(path)
	return err == nil && within(real)
}

func validateHireStart(o *Origin, scope *AuthorizedHireStart) error {
	if o == nil || !IsHireID(o.Agent) || !strings.HasPrefix(o.Agent, o.Machine+"/") || scope == nil || !scope.Validate() {
		return Errorf("forbidden", "missing authenticated hire launch scope")
	}
	return nil
}

func (s Shared) startHire(ctx context.Context, in LocalStart) (StartResult, error) {
	if err := validateHireStart(in.Origin, in.HireScope); err != nil {
		return StartResult{}, err
	}
	return s.start(ctx, in, &in.HireScope.HireStartScope)
}

func (s Shared) hireStartsIn(ctx context.Context, in LocalStartsIn) (StartPlace, error) {
	if err := validateHireStart(in.Origin, in.HireScope); err != nil {
		return StartPlace{}, err
	}
	folders := in.HireScope.Folders
	if in.HireScope.AllFolders {
		folders = []string{"/"}
	}
	return StartPlace{Folders: folders, Named: true, FolderDetails: in.folderDetails(ctx, folders, statStartFolder)}, nil
}

func (s Shared) hireSessions(ctx context.Context, in LocalSessions) (SessionsResult, error) {
	if err := validateHireStart(in.Origin, in.HireScope); err != nil {
		return SessionsResult{}, err
	}
	return s.sessions(ctx, in)
}
