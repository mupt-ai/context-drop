// Package modkit defines the authoring contract for a mod. Definitions are
// inert until a host supplies an invocation context and registers the methods.
package modkit

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// Context is supplied by the host. Identity and authority never come from input.
type Context interface {
	context.Context
	Caller() Identity
	Self() Identity
	Invoke(name string, input json.RawMessage) (json.RawMessage, error)
	Publish(name string, input json.RawMessage) error
}

type Identity struct {
	Namespace string `json:"namespace"`
	ID        string `json:"id"`
}

// Definition uses local names. An export called greet in hello is hello.greet.
type Definition struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Methods     map[string]Method `json:"methods,omitempty"`
	Events      map[string]Event  `json:"events,omitempty"`
}

type Handler func(Context, json.RawMessage) (json.RawMessage, error)

// Method pairs a callable with its public contract. Only metadata is serialized.
type Method struct {
	Description string          `json:"description,omitempty"`
	Input       json.RawMessage `json:"input"`
	Output      json.RawMessage `json:"output"`
	Run         Handler         `json:"-"`
	err         error
}

type Event struct {
	Input json.RawMessage `json:"input"`
	err   error
}

func schema[T any]() (json.RawMessage, error) {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		return nil, err
	}
	return json.Marshal(s)
}

// Handle infers both wire schemas from a typed function. The host validates
// the JSON against these schemas before and after invoking Run.
func Handle[I, O any](description string, fn func(Context, I) (O, error)) Method {
	m := Method{Description: description}
	if fn == nil {
		return m
	}
	if m.Input, m.err = schema[I](); m.err != nil {
		return m
	}
	if m.Output, m.err = schema[O](); m.err != nil {
		return m
	}
	m.Run = func(ctx Context, b json.RawMessage) (json.RawMessage, error) {
		var in I
		if err := json.Unmarshal(b, &in); err != nil {
			return nil, err
		}
		out, err := fn(ctx, in)
		if err != nil {
			return nil, err
		}
		return json.Marshal(out)
	}
	return m
}

func Emits[T any]() Event {
	b, err := schema[T]()
	return Event{Input: b, err: err}
}

var modName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
var localName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*$`)

// Core accepts self-contained JSON schemas only. Check hand-written schemas
// too, so unsupported exports fail before a host starts the mod.
func validSchema(raw json.RawMessage) bool {
	if len(raw) > 16384 {
		return false
	}
	var tree any
	if json.Unmarshal(raw, &tree) != nil || tree == nil || !inline(tree, 0) {
		return false
	}
	var schema jsonschema.Schema
	if json.Unmarshal(raw, &schema) != nil {
		return false
	}
	_, err := schema.Resolve(nil)
	return err == nil
}

func inline(node any, depth int) bool {
	if depth > 24 {
		return false
	}
	switch x := node.(type) {
	case []any:
		for _, v := range x {
			if !inline(v, depth+1) {
				return false
			}
		}
	case map[string]any:
		for k, v := range x {
			if strings.HasPrefix(k, "$") && strings.HasSuffix(strings.ToLower(k), "ref") || !inline(v, depth+1) {
				return false
			}
		}
	}
	return true
}

// Define checks declarations without running any mod code.
func Define(d Definition) (Definition, error) {
	if !modName.MatchString(d.Name) {
		return Definition{}, fmt.Errorf("invalid mod name %q", d.Name)
	}
	if len(d.Methods)+len(d.Events) == 0 {
		return Definition{}, fmt.Errorf("%s has no exports", d.Name)
	}
	valid := func(name string) bool { return localName.MatchString(name) && len(d.Name)+1+len(name) <= 128 }
	for name, m := range d.Methods {
		if m.err != nil {
			return Definition{}, fmt.Errorf("%s.%s: %w", d.Name, name, m.err)
		}
		if !valid(name) || m.Run == nil || !validSchema(m.Input) || !validSchema(m.Output) {
			return Definition{}, fmt.Errorf("invalid method %s.%s", d.Name, name)
		}
		if _, ok := d.Events[name]; ok {
			return Definition{}, fmt.Errorf("duplicate export %s.%s", d.Name, name)
		}
	}
	for name, e := range d.Events {
		if e.err != nil {
			return Definition{}, fmt.Errorf("%s.%s: %w", d.Name, name, e.err)
		}
		if !valid(name) || !validSchema(e.Input) {
			return Definition{}, fmt.Errorf("invalid event %s.%s", d.Name, name)
		}
	}
	return d, nil
}
