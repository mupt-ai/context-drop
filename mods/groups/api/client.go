// Package api provides typed calls for organization groups.
package api

import (
	"regexp"
	"strings"

	"contextdrop.dev/context-drop/modkit"
)

const (
	Name         = "groups"
	CreateMethod = Name + ".create"
	GetMethod    = Name + ".get"
	ListMethod   = Name + ".list"
	AddMethod    = Name + ".add"
	RemoveMethod = Name + ".remove"
	AccessMethod = Name + ".access"
	ExpandMethod = Name + ".expand"
	DeleteMethod = Name + ".delete"
	MaxMembers   = 256
)

var identity = regexp.MustCompile(`^(person|machine|agent|key):[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// ValidIdentity checks syntax only. The host authenticates callers.
func ValidIdentity(id string) bool { return identity.MatchString(id) }

type Group struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Owner   string   `json:"owner"`
	Members []string `json:"members"`
}
type CreateInput struct {
	Name    string   `json:"name"`
	Members []string `json:"members,omitempty"`
}
type ByID struct {
	ID string `json:"id"`
}
type ListInput struct {
	After string `json:"after,omitempty"`
}
type Change struct {
	ID     string `json:"id"`
	Member string `json:"member"`
}

func Create(ctx modkit.Invoker, in CreateInput) (Group, error) {
	return modkit.Invoke[Group](ctx, CreateMethod, in)
}
func List(ctx modkit.Invoker, in ListInput) ([]Group, error) {
	return modkit.Invoke[[]Group](ctx, ListMethod, in)
}
func Get(ctx modkit.Invoker, id string) (Group, error) {
	return modkit.Invoke[Group](ctx, GetMethod, ByID{id})
}
func Add(ctx modkit.Invoker, id, member string) (Group, error) {
	return modkit.Invoke[Group](ctx, AddMethod, Change{id, member})
}
func Remove(ctx modkit.Invoker, id, member string) (Group, error) {
	return modkit.Invoke[Group](ctx, RemoveMethod, Change{id, member})
}
func Delete(ctx modkit.Invoker, id string) (Group, error) {
	return modkit.Invoke[Group](ctx, DeleteMethod, ByID{id})
}
func Access(ctx modkit.Invoker, id string) (bool, error) {
	return modkit.Invoke[bool](ctx, AccessMethod, ByID{id})
}
func Expand(ctx modkit.Invoker, id string) ([]string, error) {
	return modkit.Invoke[[]string](ctx, ExpandMethod, ByID{id})
}

// Resolve expands group:<uuid> on the original caller's authorized path.
// Leave fan-out policy to the sending mod. Never silently truncate a roster.
func Resolve(ctx modkit.Context, address string) ([]string, error) {
	id, ok := strings.CutPrefix(address, "group:")
	if !ok || !ValidID(id) {
		return nil, &modkit.Error{Code: "invalid_input", Message: "expected group:<uuid>"}
	}
	return Expand(ctx, id)
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func ValidID(id string) bool { return uuid.MatchString(id) }
