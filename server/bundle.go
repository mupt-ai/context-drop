package server

import (
	"contextdrop.dev/context-drop/modkit"
	"encoding/json"
	"maps"
)

// Bundle adds trusted, compiled Go code to one distribution. Public routes
// must authenticate their own protocols. Grant exact method access separately.
type Bundle struct {
	Definition modkit.Definition
	Migrations []string
	Statements map[string]string
}

// settingsDefinition marks installed bundle methods for the console. Discovery
// still filters each method by the signed-in principal's permissions.
func (b Bundle) settingsDefinition() modkit.Definition {
	d := b.Definition
	d.Methods = maps.Clone(d.Methods)
	for name, m := range d.Methods {
		var schema map[string]json.RawMessage
		if json.Unmarshal(m.Input, &schema) != nil || schema == nil {
			continue
		}
		schema["x-cdrop-settings"] = json.RawMessage("true")
		if raw, err := json.Marshal(schema); err == nil {
			m.Input = raw
			d.Methods[name] = m
		}
	}
	return d
}
