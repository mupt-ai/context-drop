package storage

import (
	"encoding/json"
	"errors"
	"testing"

	"contextdrop.dev/context-drop/modkit"
	directory "contextdrop.dev/context-drop/mods/people"
	people "contextdrop.dev/context-drop/mods/people/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

// A separate consumer exercises the public directory client against the
// installed implementation. Its only SQL statement belongs to its own schema.
func TestPostgresTypedClients(t *testing.T) {
	url, ns := database(t, people.Name, "consumer")
	r := testRelay(t)
	db := Postgres(url, ns,
		Schema{Mod: people.Name, Migrations: directory.Migrations(), Statements: directory.Statements()},
		Schema{Mod: "consumer", Statements: map[string]string{"echo": "SELECT $1::jsonb"}},
	)
	app := modkit.Definition{
		Name:        "consumer",
		Requires:    map[string]string{people.Name: "*", storage.Name: "1.1.0"},
		Permissions: []string{people.CreateMethod, people.GetMethod, people.ListMethod, people.UpdateMethod, people.DeleteMethod, storage.TransactionMethod},
		Methods: map[string]modkit.Method{
			"run": modkit.Handle("Exercise directory", func(ctx modkit.Context, _ struct{}) (string, error) {
				created, err := people.Create(ctx, people.CreateInput{Name: "Ada"})
				if err != nil {
					return "", err
				}
				found, err := people.Get(ctx, created.ID)
				if err != nil {
					return "", err
				}
				if found.ID == "" || found.Name != "Ada" {
					return "", errors.New("unexpected profile")
				}
				updated, err := people.Update(ctx, people.UpdateInput{ID: found.ID, Name: new("Grace")})
				if err != nil {
					return "", err
				}
				rows, err := people.List(ctx, people.ListInput{})
				if err != nil {
					return "", err
				}
				if len(rows) != 1 || rows[0].Name != "Grace" || rows[0].ID != updated.ID {
					return "", errors.New("unexpected list")
				}
				removed, err := people.Delete(ctx, updated.ID)
				if err != nil {
					return "", err
				}
				if _, err := people.Get(ctx, updated.ID); err == nil {
					return "", errors.New("deleted profile returned")
				} else {
					var e *modkit.Error
					if !errors.As(err, &e) || e.Code != "not_found" {
						return "", err
					}
				}
				return removed.Name, nil
			}),
			"echo": modkit.Handle("Batch", func(ctx modkit.Context, _ struct{}) ([][]json.RawMessage, error) {
				return storage.Transaction(ctx,
					storage.Statement{Name: "echo", Args: json.RawMessage(`"one"`)},
					storage.Statement{Name: "echo", Args: json.RawMessage(`2`)})
			}),
		},
	}
	install(t, r, ns, app, directory.Mod(), db)
	expect(t, r, ns, "consumer.run", struct{}{}, `"Grace"`)
	expect(t, r, ns, "consumer.echo", struct{}{}, `[["one"],[2]]`)
}
