// Package api is the typed client for the people directory.
package api

import "contextdrop.dev/context-drop/modkit"

const (
	Name         = "people"
	CreateMethod = Name + ".create"
	GetMethod    = Name + ".get"
	ListMethod   = Name + ".list"
	UpdateMethod = Name + ".update"
	DeleteMethod = Name + ".delete"
)

func Create(ctx modkit.Invoker, in CreateInput) (Person, error) {
	return modkit.Invoke[Person](ctx, CreateMethod, in)
}

func Get(ctx modkit.Invoker, id string) (Person, error) {
	return modkit.Invoke[Person](ctx, GetMethod, ByID{ID: id})
}

func List(ctx modkit.Invoker, in ListInput) ([]Person, error) {
	return modkit.Invoke[[]Person](ctx, ListMethod, in)
}

func Update(ctx modkit.Invoker, in UpdateInput) (Person, error) {
	return modkit.Invoke[Person](ctx, UpdateMethod, in)
}

func Delete(ctx modkit.Invoker, id string) (Person, error) {
	return modkit.Invoke[Person](ctx, DeleteMethod, ByID{ID: id})
}
