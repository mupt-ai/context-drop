// Package counter demonstrates composition through public methods alone.
package counter

import (
	"encoding/json"
	"errors"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/counter/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func Mod() modkit.Definition {
	return modkit.Definition{
		Name: api.Name, Version: "1.0.0", Description: "Shared counter",
		Requires:    map[string]string{storage.Name: "1.0.0"},
		Permissions: []string{storage.GetMethod, storage.CASMethod},
		Methods:     map[string]modkit.Method{"increment": modkit.Handle("Increment the shared counter", increment)},
		Events:      map[string]modkit.Event{"incremented": modkit.Emits[int64]()},
	}
}

func increment(ctx modkit.Context, _ struct{}) (int64, error) {
	for ctx.Err() == nil {
		prev, err := storage.Get[int64](ctx, "count")
		if err != nil {
			return 0, err
		}
		if prev.Value == 1<<63-1 {
			return 0, errors.New("counter exhausted")
		}
		next := prev.Value + 1
		ok, err := storage.CAS(ctx, "count", next, prev.Revision)
		if err != nil {
			return 0, err
		}
		if ok {
			// Publishing is best effort. A failed notification cannot undo the write.
			payload, _ := json.Marshal(next)
			_ = ctx.Publish("incremented", payload)
			return next, nil
		}
	}
	return 0, ctx.Err()
}
