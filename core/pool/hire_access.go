package pool

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
)

// The calls that carry an owner-approved scope: the daemon takes them by that scope, not by the machine's
// own list of who may start agents. Only the org's server relays them.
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
	// The lexical request must lie beneath an approved path, and its resolved
	// location beneath that same path's resolved root. Do not permit symlink escapes.
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	within := func(root, path string) bool {
		rel, err := filepath.Rel(root, path)
		return err == nil && (rel == "." || filepath.IsLocal(rel))
	}
	return slices.ContainsFunc(s.Folders, func(folder string) bool {
		if !within(folder, path) {
			return false
		}
		root, err := filepath.EvalSymlinks(folder)
		return err == nil && within(root, real)
	})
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
