// Package plugin binds trusted server actions and describes their public catalog.
// Deploy an org plugin with the sandboxed mod SDK. Network integrations use
// extensions/sdk. Neither can register Go handlers through this package.
package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
)

type Manifest struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Actions []Action `json:"actions,omitempty"`
	Slots   []string `json:"slots,omitempty"`
	Fills   []Fill   `json:"fills,omitempty"`
}
type Action struct {
	ID    string          `json:"id"`
	Input json.RawMessage `json:"input,omitempty"`
	Event string          `json:"event,omitempty"`
}
type Fill struct {
	Slot   string `json:"slot"`
	Target string `json:"target"`
}
type Plugin struct {
	manifest Manifest
	sealed   bool
}

var valid = regexp.MustCompile("^[a-z][a-z0-9]*(-[a-z0-9]+)*$")

// New starts a declaration. Invalid built-in definitions fail at startup.
func New(id, title string, slots ...string) *Plugin {
	if !valid.MatchString(id) || title == "" {
		panic("invalid plugin " + id)
	}
	return &Plugin{manifest: Manifest{ID: id, Title: title, Slots: slices.Clone(slots)}}
}
func (p *Plugin) Fill(slot, target string) *Plugin {
	if p.sealed {
		panic("already registered " + p.manifest.ID)
	}
	p.manifest.Fills = append(p.manifest.Fills, Fill{slot, target})
	return p
}

type Binding[I, O any] struct {
	owner  *Plugin
	action Action
	run    func(context.Context, Call, I) (O, error)
}

// Bind declares one action and fixes its implementation for every caller.
func Bind[I, O any](p *Plugin, a Action, run func(context.Context, Call, I) (O, error)) Binding[I, O] {
	if p.sealed || run == nil || !valid.MatchString(a.ID) || (a.Event != "" && !valid.MatchString(a.Event)) || slices.ContainsFunc(p.manifest.Actions, func(old Action) bool { return old.ID == a.ID }) {
		panic("invalid, late or duplicate action " + p.manifest.ID + "." + a.ID)
	}
	p.manifest.Actions = append(p.manifest.Actions, a)
	return Binding[I, O]{p, a, run}
}

type Registry []*Plugin

func Register(plugins ...*Plugin) Registry {
	ids, slots, fills := map[string]bool{}, map[string]bool{}, map[Fill]bool{}
	for _, p := range plugins {
		id := p.manifest.ID
		if ids[id] {
			panic("duplicate plugin " + id)
		}
		ids[id] = true
		for _, slot := range p.manifest.Slots {
			key := id + "." + slot
			if !valid.MatchString(slot) || slots[key] {
				panic("invalid or duplicate slot " + key)
			}
			slots[key] = true
		}
	}
	for _, p := range plugins {
		for _, f := range p.manifest.Fills {
			if !slots[f.Slot] || !valid.MatchString(f.Target) || fills[f] {
				panic(fmt.Sprintf("%s: invalid or duplicate fill %v", p.manifest.ID, f))
			}
			fills[f] = true
		}
		p.sealed = true
	}
	return slices.Clone(plugins)
}

func (r Registry) Catalog() []Manifest {
	out := make([]Manifest, 0, len(r))
	for _, p := range r {
		m := p.manifest
		m.Actions = slices.Clone(m.Actions)
		m.Fills = slices.Clone(m.Fills)
		m.Slots = slices.Clone(m.Slots)
		out = append(out, m)
	}
	return out
}

// Call comes from the authenticated transport after its grant checks.
type Call struct{ Org, Actor string }
type Event struct {
	Call
	Plugin, Action, Name string
}
type Host struct {
	Registry Registry
	Call     Call
	Audit    func(Event, error)
	Publish  func(Event)
}

// Run preserves the caller's context and typed error. Only a successful action
// with a declared event publishes, synchronously, after its audit.
func (b Binding[I, O]) Run(ctx context.Context, h Host, in I) (out O, err error) {
	if b.owner == nil || !slices.Contains(h.Registry, b.owner) || h.Call.Org == "" || h.Call.Actor == "" {
		return out, fmt.Errorf("plugin action requires registration and identity")
	}
	e := Event{h.Call, b.owner.manifest.ID, b.action.ID, b.action.Event}
	if err = ctx.Err(); err == nil {
		out, err = b.run(ctx, h.Call, in)
	}
	if h.Audit != nil {
		h.Audit(e, err)
	}
	if err == nil && e.Name != "" && h.Publish != nil {
		h.Publish(e)
	}
	return
}
