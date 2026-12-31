// Package modkit defines the authoring contract for a mod. Definitions are
// inert until a host supplies an invocation context and registers the methods.
package modkit

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"

	"contextdrop.dev/context-drop/core"
	"github.com/google/jsonschema-go/jsonschema"
)

// Invoker is the call surface required by typed mod clients.
type Invoker interface {
	Invoke(name string, input json.RawMessage) (json.RawMessage, error)
}

// Context is supplied by the host. Identity and authority never come from input.
type Context interface {
	context.Context
	Caller() Identity
	Self() Identity
	Invoker() Identity
	Logger() *slog.Logger
	Invoker
	Publish(name string, input json.RawMessage) error
}

type Identity = core.Identity
type Error = core.Error

// Definition uses local names. An export called greet in hello is hello.greet.
type Definition struct {
	Routes        []Route                     `json:"-"`
	Name          string                      `json:"name"`
	Description   string                      `json:"description,omitempty"`
	Version       string                      `json:"version,omitempty"`
	Requires      map[string]string           `json:"requires,omitempty"`
	Permissions   []string                    `json:"permissions,omitempty"`
	Subscriptions map[string]Listener         `json:"-"`
	Start         func(context.Context) error `json:"-"`
	Stop          func() error                `json:"-"`
	Methods       map[string]Method           `json:"methods,omitempty"`
	Events        map[string]Event            `json:"events,omitempty"`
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
	// json.RawMessage is an encoded JSON value, not an array of bytes.
	s, err := jsonschema.For[T](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[json.RawMessage](): {}}})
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

// Define checks declarations without running any mod code.
func Define(d Definition) (Definition, error) {
	if !modName.MatchString(d.Name) {
		return Definition{}, fmt.Errorf("invalid mod name %q", d.Name)
	}
	if err := validateManifest(d); err != nil {
		return Definition{}, err
	}
	if err := validateRoutes(d.Routes); err != nil {
		return Definition{}, err
	}
	if len(d.Methods)+len(d.Events)+len(d.Subscriptions)+len(d.Routes) == 0 {
		return Definition{}, fmt.Errorf("%s has no exports", d.Name)
	}
	valid := func(name string) bool { return localName.MatchString(name) && len(d.Name)+1+len(name) <= 128 }
	for name, m := range d.Methods {
		if m.err != nil {
			return Definition{}, fmt.Errorf("%s.%s: %w", d.Name, name, m.err)
		}
		if !valid(name) || m.Run == nil || core.ValidateSchema(m.Input) != nil || core.ValidateSchema(m.Output) != nil {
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
		if !valid(name) || core.ValidateSchema(e.Input) != nil {
			return Definition{}, fmt.Errorf("invalid event %s.%s", d.Name, name)
		}
	}
	return d, nil
}

// Command annotates a method's input schema with optional consumer hints.
func Command(m Method, alias string, positionals ...string) Method {
	if m.err != nil {
		return m
	}
	var schema map[string]any
	if m.err = json.Unmarshal(m.Input, &schema); m.err != nil {
		return m
	}
	schema["x-cdrop-aliases"] = []string{alias}
	if len(positionals) > 0 {
		schema["x-cdrop-positionals"] = positionals
	}
	m.Input, m.err = json.Marshal(schema)
	return m
}
