// Package people manages profiles in an organization's directory.
package people

import (
	"errors"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/people/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func Mod() modkit.Definition {
	return modkit.Definition{
		Name: api.Name, Version: "1.0.0", Description: "Organization directory",
		Requires:    map[string]string{storage.Name: "1.1.0"},
		Permissions: []string{storage.QueryMethod},
		Methods: map[string]modkit.Method{
			"create": modkit.Handle("Create a person with a name and optional email and avatar URL", create),
			"get":    modkit.Handle("Find a person by ID", byID("get")),
			"list":   modkit.Handle("List people in ID order, optionally after the last ID of a page", list),
			"update": modkit.Handle("Update supplied fields. Empty email or avatar URL clears it.", update),
			"delete": modkit.Handle("Delete a person by ID and return the removed profile", byID("delete")),
		},
	}
}

func one(ctx modkit.Context, name string, args any) (Person, error) {
	rows, err := storage.Query[Person](ctx, name, args)
	if err != nil {
		var e *modkit.Error
		if errors.As(err, &e) && e.Code == "conflict" {
			return Person{}, &modkit.Error{Code: "conflict", Message: "email already in use"}
		}
		return Person{}, err
	}
	if len(rows) == 0 {
		return Person{}, &modkit.Error{Code: "not_found", Message: "person not found"}
	}
	return rows[0], nil
}

func create(ctx modkit.Context, in Create) (Person, error) {
	if err := normalize(&in.Name, &in.Email, &in.AvatarURL); err != nil {
		return Person{}, err
	}
	if in.Email != "" && ctx.Caller().Provider && ctx.Caller().ID == "auth" && ctx.Invoker() == ctx.Caller() {
		matches, err := storage.Query[Person](ctx, "imported", in)
		if err != nil {
			return Person{}, err
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
	}
	if in.ImportedOnly {
		return Person{}, &modkit.Error{Code: "not_found", Message: "imported person not found"}
	}
	if in.SignupID != "" {
		if !uuid.MatchString(in.SignupID) || in.Email == "" || !ctx.Caller().Provider || ctx.Caller().ID != "auth" || ctx.Invoker() != ctx.Caller() {
			return Person{}, invalid("signup_id is reserved for auth")
		}
		return one(ctx, "signup", in)
	}
	return one(ctx, "create", in)
}

func byID(method string) func(modkit.Context, ByID) (Person, error) {
	return func(ctx modkit.Context, in ByID) (Person, error) {
		if !uuid.MatchString(in.ID) {
			return Person{}, invalid("expected a UUID for id")
		}
		return one(ctx, method, in)
	}
}

func update(ctx modkit.Context, in Update) (Person, error) {
	if !uuid.MatchString(in.ID) {
		return Person{}, invalid("expected a UUID for id")
	}
	if in.Name == nil && in.Email == nil && in.AvatarURL == nil {
		return Person{}, invalid("provide at least one field to update")
	}
	if err := normalize(in.Name, in.Email, in.AvatarURL); err != nil {
		return Person{}, err
	}
	return one(ctx, "update", in)
}

func list(ctx modkit.Context, in List) ([]Person, error) {
	if in.After != "" && !uuid.MatchString(in.After) {
		return nil, invalid("expected a UUID for after")
	}
	if in.Limit == nil {
		in.Limit = new(50)
	}
	if *in.Limit < 1 || *in.Limit > 100 {
		return nil, invalid("limit must be between 1 and 100")
	}
	return storage.Query[Person](ctx, "list", in)
}
