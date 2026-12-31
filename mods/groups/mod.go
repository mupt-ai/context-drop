// Package groups manages private groups in one organization.
package groups

import (
	"slices"
	"strings"
	"unicode"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/groups/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func Mod() modkit.Definition {
	return modkit.Definition{Name: api.Name, Version: "1.0.0", Description: "Private organization groups",
		Requires: map[string]string{storage.Name: "1.1.0"}, Permissions: []string{storage.QueryMethod},
		Methods: map[string]modkit.Method{
			"create": modkit.Handle("Create a private group owned by the caller", create),
			"list":   modkit.Handle("List up to 16 of your groups after an optional ID", list),
			"get":    modkit.Handle("Read a group you belong to", byID("get")),
			"add":    modkit.Handle("Add a member as owner", change("add")),
			"remove": modkit.Handle("Remove a non-owner member as owner", change("remove")),
			"delete": modkit.Handle("Delete a group as owner", byID("delete")),
			"access": modkit.Handle("Check your own membership", access),
			"expand": modkit.Handle("Resolve a group to sorted member identities including the caller", expand),
		}}
}

func invalid(message string) error { return &modkit.Error{Code: "invalid_input", Message: message} }

type args struct {
	Caller  string   `json:"caller"`
	ID      string   `json:"id,omitempty"`
	After   string   `json:"after,omitempty"`
	Name    string   `json:"name,omitempty"`
	Members []string `json:"members,omitempty"`
	Member  string   `json:"member,omitempty"`
}

func query[T any](ctx modkit.Context, op string, a args) ([]T, error) {
	a.Caller = ctx.Caller().ID
	if ctx.Caller().Provider || ctx.Caller().Namespace != ctx.Self().Namespace || !api.ValidIdentity(a.Caller) {
		return nil, &modkit.Error{Code: "denied", Message: "organization identity required"}
	}
	if op != "create" && op != "list" && !api.ValidID(a.ID) {
		return nil, invalid("expected group UUID")
	}
	return storage.Query[T](ctx, op, a)
}

func one(ctx modkit.Context, op string, a args) (api.Group, error) {
	rows, err := query[api.Group](ctx, op, a)
	if err != nil {
		return api.Group{}, err
	}
	if len(rows) == 0 {
		return api.Group{}, &modkit.Error{Code: "not_found", Message: "group unavailable"}
	}
	if op == "add" && !slices.Contains(rows[0].Members, a.Member) {
		return api.Group{}, invalid("group member limit exceeded")
	}
	return rows[0], nil
}

func create(ctx modkit.Context, in api.CreateInput) (api.Group, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 128 || strings.IndexFunc(in.Name, unicode.IsControl) >= 0 {
		return api.Group{}, invalid("expected group name of 1 to 128 bytes")
	}
	if len(in.Members) > api.MaxMembers {
		return api.Group{}, invalid("too many members")
	}
	for _, m := range in.Members {
		if !api.ValidIdentity(m) {
			return api.Group{}, invalid("invalid member")
		}
	}
	members := append(slices.Clone(in.Members), ctx.Caller().ID)
	slices.Sort(members)
	members = slices.Compact(members)
	if len(members) > api.MaxMembers {
		return api.Group{}, invalid("group member limit exceeded")
	}
	return one(ctx, "create", args{Name: name, Members: members})
}

func list(ctx modkit.Context, in api.ListInput) ([]api.Group, error) {
	if in.After != "" && !api.ValidID(in.After) {
		return nil, invalid("expected group UUID for after")
	}
	return query[api.Group](ctx, "list", args{After: in.After})
}

func byID(op string) func(modkit.Context, api.ByID) (api.Group, error) {
	return func(ctx modkit.Context, in api.ByID) (api.Group, error) { return one(ctx, op, args{ID: in.ID}) }
}

func change(op string) func(modkit.Context, api.Change) (api.Group, error) {
	return func(ctx modkit.Context, in api.Change) (api.Group, error) {
		if !api.ValidIdentity(in.Member) {
			return api.Group{}, invalid("invalid member")
		}
		return one(ctx, op, args{ID: in.ID, Member: in.Member})
	}
}

func access(ctx modkit.Context, in api.ByID) (bool, error) {
	rows, err := query[bool](ctx, "access", args{ID: in.ID})
	return len(rows) == 1 && rows[0], err
}

func expand(ctx modkit.Context, in api.ByID) ([]string, error) {
	group, err := one(ctx, "get", args{ID: in.ID})
	if err != nil {
		return nil, err
	}
	slices.Sort(group.Members)
	return group.Members, nil
}
