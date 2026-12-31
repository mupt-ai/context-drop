package corehost

import (
	"context"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// MachineAccessTarget identifies a joined instance of a machine, not just its name.
type MachineAccessTarget struct {
	ID, Name, Owner, OwnerName, OwnerSince string
	CredentialHash                         string
}

// AccessMember is the current role and membership epoch of a signed-in person.
type AccessMember struct {
	Owner bool
	Since string
}

// CheckMachineAccess reads and locks the target and the given memberships until the hire update ends.
// The target can be absent (zero value); a nonmember is omitted from the returned map.
type CheckMachineAccess func(machine string, people ...string) (MachineAccessTarget, map[string]AccessMember, error)

// CheckLegacyMachineAccess locks the given memberships and every currently joined non-agent machine until the update ends.
type CheckLegacyMachineAccess func(people ...string) ([]MachineAccessTarget, map[string]AccessMember, error)

// MachineAccessHost is private to the server and built-in hires.
type MachineAccessHost interface {
	MachineAccessTargets(org string) ([]MachineAccessTarget, error)
	UpdateMachineAccess(ctx context.Context, name, org string, v any, fn func(CheckMachineAccess) error) error
	UpdateLegacyMachineAccess(ctx context.Context, name, org string, v any, fn func(CheckLegacyMachineAccess) error) error
	ConsoleBase() string
}

// MachineAccess is a current owner-approved policy for one hire/machine pair.
// A zero policy with a nonempty ID is a denial, where an empty ID is no policy at all.
type MachineAccess struct {
	ID    string
	Read  bool
	Start *agentapi.AuthorizedHireStart
}
