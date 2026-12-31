// Package api is the typed client for the counter mod.
package api

import "contextdrop.dev/context-drop/modkit"

const (
	Name             = "counter"
	IncrementMethod  = Name + ".increment"
	IncrementedEvent = Name + ".incremented"
)

func Increment(ctx modkit.Invoker) (int64, error) {
	return modkit.Invoke[int64](ctx, IncrementMethod, struct{}{})
}
