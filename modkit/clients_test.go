package modkit_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	countermod "contextdrop.dev/context-drop/mods/counter"
	counter "contextdrop.dev/context-drop/mods/counter/api"
	store "contextdrop.dev/context-drop/mods/storage"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func TestTypedClientComposition(t *testing.T) {
	var deny, visited atomic.Bool
	r, url := relay(t, func(_ context.Context, subject core.Identity, a core.Access) bool {
		if a.Name == storage.CASMethod && subject.ID == "consumer" {
			if a.Caller.ID != "alice" || len(a.Via) != 2 || a.Via[0].ID != "consumer" || a.Via[1].ID != counter.Name {
				t.Errorf("unexpected access: %+v", a)
			}
			visited.Store(true)
			return !deny.Load()
		}
		return true
	})
	consumer := modkit.Definition{
		Name:        "consumer",
		Requires:    map[string]string{counter.Name: "*", storage.Name: "*"},
		Permissions: []string{counter.IncrementMethod, storage.SetMethod, storage.ListMethod, storage.DeleteMethod},
		Methods: map[string]modkit.Method{
			"increment": modkit.Handle("Increment", func(ctx modkit.Context, _ struct{}) (int64, error) {
				return counter.Increment(ctx)
			}),
			"denied": modkit.Handle("Undeclared read", func(ctx modkit.Context, _ struct{}) (storage.Record[int], error) {
				return storage.Get[int](ctx, "count")
			}),
			"private": modkit.Handle("Own values", func(ctx modkit.Context, _ struct{}) (bool, error) {
				if _, err := storage.Set(ctx, "count", 99); err != nil {
					return false, err
				}
				keys, err := storage.List(ctx, "co")
				if err != nil {
					return false, err
				}
				if len(keys) != 1 || keys[0] != "count" {
					return false, errors.New("unexpected keys")
				}
				return storage.Delete(ctx, "count")
			}),
		},
	}
	install(t, r, "a", consumer, countermod.Mod(), store.Mod())
	denied(t, url, "consumer.denied", struct{}{})
	deny.Store(true)
	denied(t, url, "consumer.increment", struct{}{})
	deny.Store(false)
	visited.Store(false)
	check(t, url, "a", "consumer.increment", "1")
	if !visited.Load() {
		t.Fatal("nested storage call skipped policy")
	}
	check(t, url, "a", "consumer.private", "true")
	check(t, url, "a", "consumer.increment", "2")
}
