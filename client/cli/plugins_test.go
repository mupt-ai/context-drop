package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/plugin"
)

func TestPluginDirectoryLifecycle(t *testing.T) {
	joinModOrg(t)
	dir := filepath.Join(t.TempDir(), "briefing")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile("../../services/mods/examples/briefing.ts")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile("../../docs/mods.mdx")
	if err != nil || !strings.Contains(string(doc), string(src)) {
		t.Fatal("the docs should contain the working briefing plugin")
	}
	run := func(args ...string) string {
		t.Helper()
		out, stderr, err := executeRoot(t, append([]string{"plugin"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, stderr)
		}
		return out
	}
	deploy := func(source string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "index.ts"), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
		run("deploy", dir)
	}
	listed := func() bool {
		var list []plugin.Manifest
		if err := json.Unmarshal([]byte(run("list", "--json")), &list); err != nil {
			t.Fatal(err)
		}
		for _, p := range list {
			if p.ID == "mod.morning-briefing" {
				if p.Title != "Morning briefing" || len(p.Actions) != 1 || p.Actions[0].ID != "run" || len(p.Fills) != 1 || p.Fills[0].Target != "mods/morning-briefing" {
					t.Fatalf("catalog: %+v", p)
				}
				return true
			}
		}
		return false
	}
	deploy(string(src))
	if !listed() {
		t.Fatal("missing plugin")
	}
	if got := run("run", "mod.morning-briefing"); !strings.Contains(got, "agents waiting for input") {
		t.Fatal(got)
	}
	deploy(strings.Replace(string(src), "agents waiting for input", "waiting agents", 1))
	if got := run("run", "mod.morning-briefing"); !strings.Contains(got, "waiting agents") {
		t.Fatal(got)
	}
	run("revoke", "mod.morning-briefing")
	if listed() {
		t.Fatal("revoked plugin remained visible")
	}
	if _, _, err := executeRoot(t, "plugin", "run", "mod.morning-briefing"); err == nil {
		t.Fatal("revoked plugin ran")
	}
}

func TestSandboxPluginID(t *testing.T) {
	for _, id := range []string{"console", "mods", "briefing", "mod.", "mod.foo/bar"} {
		for _, verb := range []string{"run", "revoke"} {
			if _, _, err := executeRoot(t, "plugin", verb, id); err == nil || !strings.Contains(err.Error(), "expected mod.NAME") {
				t.Errorf("%s %s: %v", verb, id, err)
			}
		}
	}
}
