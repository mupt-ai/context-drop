package modkit

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"

	"contextdrop.dev/context-drop/core"
)

// Listener processes a publication in its original call chain.
type Listener func(Context, json.RawMessage) error

func On[T any](fn func(Context, T) error) Listener {
	if fn == nil {
		return nil
	}
	return func(ctx Context, b json.RawMessage) error {
		var in T
		if err := json.Unmarshal(b, &in); err != nil {
			return err
		}
		return fn(ctx, in)
	}
}

type invocation struct {
	context.Context
	call   *core.Call
	access core.Access
	mod    *installed
}

func (c *invocation) Logger() *slog.Logger {
	return slog.Default().With("namespace", c.Self().Namespace, "mod", c.Self().ID, "method", c.access.Name)
}
func (c *invocation) Caller() Identity { return c.access.Caller }
func (c *invocation) Self() Identity   { return c.access.Owner }
func (c *invocation) Invoker() Identity {
	if path := c.access.Via; len(path) > 0 {
		return path[len(path)-1]
	}
	return c.Caller()
}

func (c *invocation) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	if err := c.Err(); err != nil {
		return nil, err
	}
	if !slices.Contains(c.mod.def.Permissions, name) {
		return nil, &core.Error{Code: "denied", Message: "undeclared method"}
	}
	return c.call.Invoke(name, input)
}

func (c *invocation) Publish(name string, input json.RawMessage) error {
	if err := c.Err(); err != nil {
		return err
	}
	if _, ok := c.mod.def.Events[name]; !ok {
		return &core.Error{Code: "denied", Message: "undeclared event"}
	}
	return c.call.Publish(c.mod.def.Name+"."+name, input)
}

// Invoke is a typed convenience for JSON on the same authorized call path.
func Invoke[O any](ctx Context, name string, in any) (O, error) {
	var out O
	b, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	b, err = ctx.Invoke(name, b)
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(b, &out)
	return out, err
}
