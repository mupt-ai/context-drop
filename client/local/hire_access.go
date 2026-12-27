package local

import (
	"context"
	"strings"

	"contextdrop.dev/context-drop/core/pool"
)

func validateHireStart(o *pool.Origin, scope *pool.AuthorizedHireStart) error {
	if o == nil || !pool.IsHireID(o.Agent) || !strings.HasPrefix(o.Agent, o.Machine+"/") || scope == nil || !scope.Validate() {
		return pool.Errorf("forbidden", "missing authenticated hire launch scope")
	}
	return nil
}

func (s Shared) StartHire(ctx context.Context, in pool.LocalStart) (pool.StartResult, error) {
	if err := validateHireStart(in.Origin, in.HireScope); err != nil {
		return pool.StartResult{}, err
	}
	return s.start(ctx, in, &in.HireScope.HireStartScope)
}

func (s Shared) HireStartsIn(ctx context.Context, in pool.LocalStartsIn) (pool.StartPlace, error) {
	if err := validateHireStart(in.Origin, in.HireScope); err != nil {
		return pool.StartPlace{}, err
	}
	folders := in.HireScope.Folders
	if in.HireScope.AllFolders {
		folders = []string{"/"}
	}
	return pool.StartPlace{Folders: folders, Named: true, FolderDetails: folderDetails(ctx, in, folders, statStartFolder)}, nil
}

func (s Shared) HireSessions(ctx context.Context, in pool.LocalSessions) (pool.SessionsResult, error) {
	if err := validateHireStart(in.Origin, in.HireScope); err != nil {
		return pool.SessionsResult{}, err
	}
	return s.sessions(ctx, in)
}
