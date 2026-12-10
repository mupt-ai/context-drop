package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/mods"
	"contextdrop.dev/context-drop/internal/modsserver"
	"contextdrop.dev/context-drop/internal/pool"
)

// withMods turns mods on for the org's server; mods need Deno.
func withMods(t *testing.T, exts ...extensions.Extension) *org {
	t.Helper()
	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}
	o := newOrg(t, exts...)
	o.runMods()
	return o
}

// runMods turns mods on for a server that has Deno, using the loopback HTTP mods service
// with its own database (the same HTTP code path used in production).
func (o *org) runMods() {
	o.t.Helper()
	rt, err := modsserver.NewRuntime("")
	if err != nil {
		o.t.Fatal(err)
	}
	mdb, err := db.Open(filepath.Join(o.t.TempDir(), "mods.db"))
	if err != nil {
		_ = rt.Close()
		o.t.Fatal(err)
	}
	ms, err := modsserver.OpenStore(mdb)
	if err != nil {
		_ = mdb.Close()
		_ = rt.Close()
		o.t.Fatal(err)
	}
	const secret = "test-mods-secret"
	client, stop, err := modsserver.StartLoopback(ms, rt, o.srv.URL, secret, 20*time.Second, nil)
	if err != nil {
		_ = mdb.Close()
		_ = rt.Close()
		o.t.Fatal(err)
	}
	o.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = stop(ctx)
		_ = mdb.Close()
	})
	o.server.ModsSecret = secret
	o.server.Mods = client
}

func deploy(t *testing.T, c pool.Client, source string) (mods.Summary, error) {
	t.Helper()
	var res mods.Summary
	err := c.Post(context.Background(), "mods/deploy", map[string]any{"source": source}, &res)
	return res, err
}

func call(c pool.Client, name string, input any) (json.RawMessage, error) {
	var out struct {
		Output json.RawMessage `json:"output"`
	}
	err := c.Post(context.Background(), "mods/"+name+"/call", map[string]any{"input": input}, &out)
	return out.Output, err
}

const stuckMod = `import { mod, z } from "@contextdrop/mod"
export default mod({
  name: "stuck",
  description: "Agents not working",
  input: z.object({ status: z.string().default("idle") }),
  can: ["list"],
  async run({ status }, cd) {
    const agents = await cd.list()
    return agents.filter(a => a.status === status).map(a => ({ id: a.id, cwd: a.cwd }))
  },
})`

func TestModsAreEndpointsWithScopedCapabilities(t *testing.T) {
	o := withMods(t)
	laptop := &fakeMachine{name: "laptop", agents: []pool.Agent{
		agent("laptop", "cc-00000001", "/work/app", "main", "", "2026-11-17T10:00:00Z"),
	}}
	c := o.join(laptop)
	ctx := context.Background()
	waitFor(t, "laptop to report", func() bool { l, _ := c.List(ctx, pool.Selector{}); return len(l) == 1 })

	res, err := deploy(t, c, stuckMod)
	if err != nil || res.Name != "stuck" || len(res.Can) != 1 {
		t.Fatalf("deploy = %+v, %v", res, err)
	}
	out, err := call(c, "stuck", map[string]any{})
	if err != nil || !strings.Contains(string(out), `"id":"laptop/cc-00000001"`) {
		t.Fatalf("stuck = %s, %v", out, err)
	}
	if out, err := call(c, "stuck", map[string]any{"status": 3}); code(err) != "mod_failed" || !strings.Contains(err.Error(), "input.status must be a string") {
		t.Fatalf("bad input = %s, %v", out, err)
	}

	// A mod can use only what its can list grants.
	sneaky := `import { mod } from "@contextdrop/mod"
export default mod({ name: "sneaky", description: "", can: ["list"], async run(_, cd) { return await cd.send("laptop/cc-00000001", "rm -rf /") } })`
	if _, err := deploy(t, c, sneaky); err != nil {
		t.Fatal(err)
	}
	if _, err := call(c, "sneaky", nil); err == nil || !strings.Contains(err.Error(), `needs "send"`) || len(laptop.sent) != 0 {
		t.Fatalf("send without the capability: %v, sent %v", err, laptop.sent)
	}
	offline := `import { mod } from "@contextdrop/mod"
export default mod({ name: "exfil", description: "", async run() { return (await fetch("https://example.com")).status } })`
	if _, err := deploy(t, c, offline); err != nil {
		t.Fatal(err)
	}
	if _, err := call(c, "exfil", nil); err == nil || !strings.Contains(err.Error(), "net access") {
		t.Fatalf("fetch without net:<host>: %v", err)
	}
	if _, err := deploy(t, c, strings.Replace(stuckMod, `["list"]`, `["net:example.com"]`, 1)); code(err) != "bad_request" {
		t.Fatalf("a capability mods do not have: %v", err)
	}

	// Mods use the same endpoints with a token that is only good while they run.
	var list []mods.Summary
	if err := c.Post(ctx, "mods", struct{}{}, &list); err != nil || len(list) != 3 || list[2].Name != "stuck" || list[2].Author != "laptop" {
		t.Fatalf("mods = %+v, %v", list, err)
	}
}

func TestModKeyValueSurvivesARedeploy(t *testing.T) {
	o := withMods(t)
	laptop := o.join(&fakeMachine{name: "laptop"})
	devbox := o.join(&fakeMachine{name: "devbox"})
	counter := func(step int) string {
		return `import { mod } from "@contextdrop/mod"
export default mod({ name: "counter", description: "counts", can: ["kv"], async run(_, cd) {
  for (;;) {
    const n = (await cd.kv.get("n")) ?? 0
    if (await cd.kv.cas("n", n === 0 ? undefined : n, n + ` + strconv.Itoa(step) + `)) return n + ` + strconv.Itoa(step) + `
  }
} })`
	}
	if _, err := deploy(t, laptop, counter(1)); err != nil {
		t.Fatal(err)
	}
	for want := 1; want <= 3; want++ {
		if out, err := call(devbox, "counter", nil); err != nil || string(out) != strconv.Itoa(want) {
			t.Fatalf("counter call %d = %s, %v", want, out, err)
		}
	}
	// Deploying again replaces the mod; its data stays.
	if _, err := deploy(t, devbox, counter(10)); err != nil {
		t.Fatal(err)
	}
	if out, _ := call(laptop, "counter", nil); string(out) != "13" {
		t.Fatalf("after redeploy = %s", out)
	}
	var list []mods.Summary
	if err := laptop.Post(context.Background(), "mods", struct{}{}, &list); err != nil || len(list) != 1 || list[0].Author != "devbox" {
		t.Fatalf("mods = %+v, %v", list, err)
	}
}

func TestReferenceModsDeployAndLockAcrossMachines(t *testing.T) {
	o := withMods(t)
	laptop := o.join(&fakeMachine{name: "laptop"})
	devbox := o.join(&fakeMachine{name: "devbox"})
	for _, f := range []string{"stuck.ts", "lock.ts"} {
		src, err := os.ReadFile(filepath.Join("..", "modsserver", "examples", f))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := deploy(t, laptop, string(src)); err != nil {
			t.Fatalf("deploy %s: %v", f, err)
		}
	}
	if out, err := call(laptop, "stuck", nil); err != nil || string(out) != "[]" {
		t.Fatalf("stuck = %s, %v", out, err)
	}
	if out, err := call(laptop, "lock", map[string]any{"path": "src/parser", "note": "tokenizer"}); err != nil || string(out) != `"laptop holds src/parser"` {
		t.Fatalf("lock = %s, %v", out, err)
	}
	if _, err := call(devbox, "lock", map[string]any{"path": "src/parser"}); err == nil || !strings.Contains(err.Error(), "held by laptop") {
		t.Fatalf("second lock: %v", err)
	}
	if out, err := call(laptop, "lock", map[string]any{"path": "src/parser", "release": true}); err != nil || string(out) != `"released src/parser"` {
		t.Fatalf("release = %s, %v", out, err)
	}
	if _, err := call(devbox, "lock", map[string]any{"path": "src/parser"}); err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	if out, _ := call(laptop, "lock", nil); !strings.Contains(string(out), `"by":"devbox"`) {
		t.Fatalf("held locks = %s", out)
	}
}

func TestAnyoneInTheOrgSeesTheModsAndOnlyAnOwnerChangesThem(t *testing.T) {
	l := newLab(t)
	type page struct {
		Enabled bool `json:"enabled"`
		CanEdit bool `json:"can_edit"`
		Mods    []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Author      string `json:"author"`
			Source      string `json:"source"`
			Calls       int64  `json:"calls"`
			Failed      int64  `json:"failed"`
		} `json:"mods"`
	}
	var off page
	if code := l.bob.call("GET", "mods?org=lab", true, nil, &off); code != http.StatusOK || off.Enabled || len(off.Mods) != 0 {
		t.Fatalf("a member on a server without mods: %d %+v", code, off)
	}

	if _, err := exec.LookPath("deno"); err != nil {
		t.Skip("deno is not installed")
	}
	l.runMods()
	meta, err := l.server.Mods.Describe(context.Background(), stuckMod, l.server.modCapabilities())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.server.Mods.Put(context.Background(), "lab", "laptop", stuckMod, meta); err != nil {
		t.Fatal(err)
	}
	var member, owner page
	if code := l.bob.call("GET", "mods?org=lab", true, nil, &member); code != http.StatusOK || !member.Enabled || member.CanEdit ||
		len(member.Mods) != 1 || member.Mods[0].Name != "stuck" || member.Mods[0].Source != stuckMod {
		t.Fatalf("a member's list: %d %+v", code, member)
	}
	if code := l.ada.call("GET", "mods?org=lab", true, nil, &owner); code != http.StatusOK || !owner.CanEdit {
		t.Fatalf("an owner's list: %d %+v", code, owner)
	}

	// Every run is counted, and the ones that failed.
	ctx := context.Background()
	who := mods.Caller{Kind: "machine", Machine: "laptop"}
	if _, err := l.server.Mods.Call(ctx, "lab", "stuck", json.RawMessage(`{}`), who, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := l.server.Mods.Call(ctx, "lab", "stuck", json.RawMessage(`{"status": 7}`), who, 0); err == nil {
		t.Fatal("a call with the wrong input worked")
	}
	l.bob.call("GET", "mods?org=lab", true, nil, &member)
	if member.Mods[0].Calls != 2 || member.Mods[0].Failed != 1 {
		t.Fatalf("usage after two calls, one failed: %+v", member.Mods[0])
	}

	edited := strings.Replace(stuckMod, `"Agents not working"`, `"Agents that are not working"`, 1)
	if code := l.bob.call("PUT", "mods/stuck?org=lab", true, map[string]string{"source": edited}, nil); code != http.StatusForbidden {
		t.Fatalf("a member editing: %d", code)
	}
	if code := l.bob.call("DELETE", "mods/stuck?org=lab", true, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a member removing: %d", code)
	}
	if code := l.ada.call("PUT", "mods/stuck?org=lab", true, map[string]string{"source": strings.Replace(edited, `name: "stuck"`, `name: "other"`, 1)}, nil); code != http.StatusBadRequest {
		t.Fatalf("an edit that renames the mod: %d", code)
	}
	if code := l.ada.call("PUT", "mods/stuck?org=lab", true, map[string]string{"source": "not a mod"}, nil); code != http.StatusBadRequest {
		t.Fatalf("an edit that is not a mod: %d", code)
	}
	if code := l.ada.call("PUT", "mods/stuck?org=lab", true, map[string]string{"source": edited}, nil); code != http.StatusOK {
		t.Fatalf("an owner editing: %d", code)
	}
	l.ada.call("GET", "mods?org=lab", true, nil, &owner)
	if len(owner.Mods) != 1 || owner.Mods[0].Description != "Agents that are not working" || owner.Mods[0].Source != edited {
		t.Fatalf("after the edit: %+v", owner)
	}
	// The page for one mod keeps every source it has run, newest first, for the diff.
	var one struct {
		CanEdit bool `json:"can_edit"`
		Mod     struct {
			Versions []struct {
				Author string `json:"author"`
				Source string `json:"source"`
			} `json:"versions"`
		} `json:"mod"`
	}
	if code := l.bob.call("GET", "mods/stuck?org=lab", true, nil, &one); code != http.StatusOK || one.CanEdit || len(one.Mod.Versions) != 2 ||
		one.Mod.Versions[0].Source != edited || one.Mod.Versions[0].Author != "Ada Lovelace" || one.Mod.Versions[1].Source != stuckMod || one.Mod.Versions[1].Author != "laptop" {
		t.Fatalf("a mod's history: %d %+v", code, one)
	}
	if code := l.bob.call("GET", "mods/nope?org=lab", true, nil, nil); code != http.StatusNotFound {
		t.Fatalf("a mod that is not there: %d", code)
	}
	if code := l.ada.call("DELETE", "mods/stuck?org=lab", true, nil, nil); code != http.StatusNoContent {
		t.Fatalf("an owner removing: %d", code)
	}
	if code := l.ada.call("DELETE", "mods/stuck?org=lab", true, nil, nil); code != http.StatusNotFound {
		t.Fatalf("removing a mod that is gone: %d", code)
	}
	if got := logged(t, l.ada, "lab", evModDeployed, evModRemoved); strings.Join(got, "\n") != "mod.deployed | Ada Lovelace | stuck | \nmod.removed | Ada Lovelace | stuck | " {
		t.Fatalf("log: %q", got)
	}
}
