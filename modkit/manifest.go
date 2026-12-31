package modkit

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"golang.org/x/mod/semver"
)

// Versions use full semantic versions without a leading v. A requirement is
// either "*" or an inclusive minimum. Dependency presence grants no access.
func version(s string) bool {
	base, _, _ := strings.Cut(s, "-")
	base, _, _ = strings.Cut(base, "+")
	return strings.Count(base, ".") == 2 && semver.IsValid("v"+s)
}

func validateManifest(d Definition) error {
	if d.Version != "" && !version(d.Version) {
		return fmt.Errorf("%s: invalid version %q", d.Name, d.Version)
	}
	for dep, min := range d.Requires {
		if !modName.MatchString(dep) || dep == d.Name || min != "*" && !version(min) {
			return fmt.Errorf("%s: invalid dependency %s %s", d.Name, dep, min)
		}
	}
	check := func(name string) bool {
		mod, local, ok := strings.Cut(name, ".")
		return ok && len(name) <= 128 && modName.MatchString(mod) && localName.MatchString(local) && (d.Requires[mod] != "" || mod == d.Name)
	}
	seen := map[string]bool{}
	for _, name := range d.Permissions {
		if !check(name) || seen[name] {
			return fmt.Errorf("%s: invalid or repeated permission %q", d.Name, name)
		}
		seen[name] = true
	}
	for name, h := range d.Subscriptions {
		if !check(name) || h == nil {
			return fmt.Errorf("%s: invalid subscription %q", d.Name, name)
		}
	}
	return nil
}

type Manifest struct {
	Name          string            `json:"name"`
	Version       string            `json:"version,omitempty"`
	Description   string            `json:"description,omitempty"`
	Requires      map[string]string `json:"requires,omitempty"`
	Permissions   []string          `json:"permissions,omitempty"`
	Methods       []string          `json:"methods,omitempty"`
	Events        []string          `json:"events,omitempty"`
	Subscriptions []string          `json:"subscriptions,omitempty"`
}

func (d Definition) Manifest() Manifest {
	return Manifest{
		Name: d.Name, Version: d.Version, Description: d.Description,
		Requires: maps.Clone(d.Requires), Permissions: slices.Clone(d.Permissions),
		Methods: slices.Sorted(maps.Keys(d.Methods)), Events: slices.Sorted(maps.Keys(d.Events)), Subscriptions: slices.Sorted(maps.Keys(d.Subscriptions)),
	}
}

func (d Definition) clone() Definition {
	d.Routes = slices.Clone(d.Routes)
	d.Requires = maps.Clone(d.Requires)
	d.Permissions = slices.Clone(d.Permissions)
	d.Methods = maps.Clone(d.Methods)
	d.Events = maps.Clone(d.Events)
	d.Subscriptions = maps.Clone(d.Subscriptions)
	return d
}

func (h *Host) resolve(defs []Definition) ([]Definition, error) {
	all := make(map[string]Definition)
	for name, m := range h.mods {
		all[name] = m.def
	}
	for _, d := range defs {
		if _, ok := all[d.Name]; ok {
			return nil, fmt.Errorf("%s already installed or repeated", d.Name)
		}
		if _, err := Define(d); err != nil {
			return nil, err
		}
		all[d.Name] = d.clone()
	}
	var order []Definition
	visiting, done := map[string]bool{}, map[string]bool{}
	var visit func(string) error
	visit = func(name string) error {
		if h.mods[name] != nil || done[name] {
			return nil
		}
		if visiting[name] {
			return fmt.Errorf("dependency cycle at %s", name)
		}
		visiting[name] = true
		d := all[name]
		for _, dep := range slices.Sorted(maps.Keys(d.Requires)) {
			target, ok := all[dep]
			min := d.Requires[dep]
			if !ok || min != "*" && (target.Version == "" || semver.Compare("v"+target.Version, "v"+min) < 0) {
				return fmt.Errorf("%s requires %s %s", name, dep, min)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		for _, method := range d.Permissions {
			mod, local, _ := strings.Cut(method, ".")
			if _, ok := all[mod].Methods[local]; !ok {
				return fmt.Errorf("%s requests unknown method %s", name, method)
			}
		}
		for topic := range d.Subscriptions {
			mod, local, _ := strings.Cut(topic, ".")
			if _, ok := all[mod].Events[local]; !ok {
				return fmt.Errorf("%s subscribes to unknown event %s", name, topic)
			}
		}
		done[name] = true
		order = append(order, d)
		return nil
	}
	for _, d := range defs {
		if err := visit(d.Name); err != nil {
			return nil, err
		}
	}
	return order, nil
}
