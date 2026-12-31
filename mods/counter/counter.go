// Package counter demonstrates composition through public methods alone.
package counter

import (
	"encoding/json"
	"errors"

	"contextdrop.dev/context-drop/modkit"
)

func Mod() modkit.Definition {
	return modkit.Definition{
		Name: "counter", Version: "1.0.0", Description: "Shared counter",
		Requires:    map[string]string{"storage": "1.0.0"},
		Permissions: []string{"storage.get", "storage.cas"},
		Methods:     map[string]modkit.Method{"increment": modkit.Handle("Increment the shared counter", increment)},
		Events:      map[string]modkit.Event{"incremented": modkit.Emits[int64]()},
	}
}

type current struct {
	Value    int64  `json:"value"`
	Revision string `json:"revision"`
}

func increment(ctx modkit.Context, _ struct{}) (int64, error) {
	for ctx.Err() == nil {
		prev, err := modkit.Invoke[current](ctx, "storage.get", map[string]string{"key": "count"})
		if err != nil {
			return 0, err
		}
		if prev.Value == 1<<63-1 {
			return 0, errors.New("counter exhausted")
		}
		next := prev.Value + 1
		ok, err := modkit.Invoke[bool](ctx, "storage.cas", map[string]any{"key": "count", "expected": prev.Revision, "value": next})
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
