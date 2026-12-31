// Package harnesses provides native CLI adapters and a machine polling worker.
package harnesses

import (
	"errors"
	"os/exec"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/modkit"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	"contextdrop.dev/context-drop/mods/harnesses/api"
)

func Mod() modkit.Definition {
	return modkit.Definition{Name: api.Name, Version: "1.0.0", Methods: map[string]modkit.Method{
		"list": modkit.Handle("List supported native CLI adapters", func(modkit.Context, struct{}) ([]api.Harness, error) { return api.Catalog(), nil }),
	}}
}

// Argv preserves caller arguments verbatim. Prompt selects a noninteractive
// invocation. Leave it empty to supply the entire argument vector yourself.
func Argv(l agents.Launch) ([]string, error) {
	h, ok := api.Lookup(l.Kind)
	if !ok {
		return nil, errors.New("unknown harness")
	}
	argv := []string{h.Binary}
	if l.Prompt == "" {
		return append(argv, l.Args...), nil
	}
	switch h.Kind {
	case "codex":
		argv = append(argv, "exec")
	case "opencode":
		argv = append(argv, "run")
	case "claude", "pi":
		argv = append(argv, "-p")
	case "antigravity":
		// agy consumes the next argument as the value of -p.
		return append(append(argv, l.Args...), "-p", l.Prompt), nil
	}
	return append(append(argv, l.Args...), "--", l.Prompt), nil
}

// Runner is configured locally. Neither executable overrides nor the base
// environment can be supplied by a relay request.
type Runner struct {
	Binaries map[string]string
	Env      []string
	RelayURL string
}

func (r Runner) Command(w agents.Work) (*exec.Cmd, error) {
	argv, err := Argv(w.Launch)
	if err != nil {
		return nil, err
	}
	h, _ := api.Lookup(w.Launch.Kind)
	if path := r.Binaries[h.Kind]; path != "" {
		argv[0] = path
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = w.Launch.Dir
	cmd.Env = slices.DeleteFunc(slices.Clone(r.Env), func(s string) bool { return strings.HasPrefix(strings.ToUpper(s), "CDROP_") })
	cmd.Env = append(cmd.Env, "CDROP_RELAY_URL="+r.RelayURL, "CDROP_RELAY_TOKEN="+w.Token, "CDROP_AGENT_ID="+w.Agent.ID)
	return cmd, nil
}
