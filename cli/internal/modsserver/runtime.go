// Package modsserver implements the standalone Context Drop mods service: Deno sandboxed execution,
// persistent storage (mods, mod_kv, mod_versions, mod_calls), one-time migration from a legacy core
// database, and the HTTP API used both standalone (cmd/context-drop-mods) and in-process on loopback.
package modsserver

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/mods"
)

//go:embed js/mod.ts js/runner.ts
var jsFiles embed.FS

// Runtime runs mod source in Deno, one process per call.
type Runtime struct {
	deno string
	dir  string // holds mod.ts and runner.ts; each call gets a directory beneath it
	// MemoryMB caps the V8 heap of one call.
	MemoryMB int
}

// NewRuntime prepares a runtime. deno is the Deno executable; empty looks it up on PATH.
func NewRuntime(deno string) (*Runtime, error) {
	if deno == "" {
		found, err := exec.LookPath("deno")
		if err != nil {
			return nil, errors.New("deno is not installed; mods need it (set CONTEXT_DROP_DENO)")
		}
		deno = found
	}
	dir, err := os.MkdirTemp("", "context-drop-mods-")
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"mod.ts", "runner.ts"} {
		b, err := jsFiles.ReadFile("js/" + name)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			return nil, err
		}
	}
	return &Runtime{deno: deno, dir: dir, MemoryMB: 256}, nil
}

// Close removes the runtime's temporary directory.
func (r *Runtime) Close() error {
	if r == nil || r.dir == "" {
		return nil
	}
	return os.RemoveAll(r.dir)
}

// API is how a running mod reaches the org server and the mods service's KV endpoint.
type API struct {
	Base   string `json:"base"`
	KVBase string `json:"kv_base,omitempty"`
	Org    string `json:"org"`
	Token  string `json:"token"`
}

type invocation struct {
	Mode   string          `json:"mode"`
	Input  json.RawMessage `json:"input,omitempty"`
	Caller any             `json:"caller,omitempty"`
	API    *API            `json:"api,omitempty"`
}

type outcome struct {
	OK     bool            `json:"ok"`
	Output json.RawMessage `json:"output"`
	Error  string          `json:"error"`
}

// ErrMod is a failure inside the mod itself (a thrown error, bad input), as opposed to the runtime.
type ErrMod struct{ Message string }

func (e *ErrMod) Error() string { return e.Message }

// exec runs one call and returns the mod's output. allowNet lists the only hosts the mod may reach
// (the org server and the mods service for KV); empty means no network at all. extTypes maps
// extension names to TypeScript source files exposed via "@contextdrop/ext/<name>" in the import map.
func (r *Runtime) exec(ctx context.Context, source string, inv invocation, allowNet []string, timeout time.Duration, extTypes ...map[string]string) (json.RawMessage, error) {
	call, err := os.MkdirTemp(r.dir, "call-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(call)
	imports := map[string]string{
		"@contextdrop/mod": "file://" + filepath.Join(r.dir, "mod.ts"),
	}
	files := map[string]string{
		"mod.ts":   source,
		"entry.ts": fmt.Sprintf("import def from \"./mod.ts\"\nimport { main } from %q\nawait main(def)\n", "file://"+filepath.Join(r.dir, "runner.ts")),
	}
	if len(extTypes) > 0 {
		for name, ts := range extTypes[0] {
			if !mods.ValidName(name) || strings.TrimSpace(ts) == "" {
				continue
			}
			fileName := "ext_" + name + ".ts"
			files[fileName] = ts
			imports["@contextdrop/ext/"+name] = "file://" + filepath.Join(call, fileName)
		}
	}
	importMapBytes, err := json.Marshal(map[string]any{"imports": imports})
	if err != nil {
		return nil, err
	}
	files["import_map.json"] = string(importMapBytes)
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(call, name), []byte(body), 0o600); err != nil {
			return nil, err
		}
	}
	args := []string{"run", "--quiet", "--no-prompt", "--no-config", "--no-remote", "--no-npm",
		"--import-map=" + filepath.Join(call, "import_map.json"),
		"--v8-flags=--max-old-space-size=" + strconv.Itoa(r.MemoryMB)}
	if hosts := dedupNonEmpty(allowNet); len(hosts) > 0 {
		args = append(args, "--allow-net="+strings.Join(hosts, ","))
	}
	args = append(args, filepath.Join(call, "entry.ts"))
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.deno, args...)
	cmd.Dir = call
	cmd.Env = []string{"NO_COLOR=1", "HOME=" + call, "DENO_DIR=" + filepath.Join(r.dir, "cache"), "PATH=/usr/bin:/bin"}
	stdin, _ := json.Marshal(inv)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 2 * time.Second
	runErr := cmd.Run()
	logs := tail(stderr.String(), 8<<10)
	if ctx.Err() == context.DeadlineExceeded {
		return nil, &ErrMod{Message: fmt.Sprintf("the mod ran longer than %s and was stopped", timeout)}
	}
	var res outcome
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &res); err != nil {
		msg := strings.TrimSpace(logs)
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		return nil, &ErrMod{Message: "the mod did not run: " + tail(msg, 2000)}
	}
	if !res.OK {
		return nil, &ErrMod{Message: res.Error}
	}
	return res.Output, nil
}

func dedupNonEmpty(items []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range items {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// Describe loads source without running it and returns its metadata.
func (r *Runtime) Describe(ctx context.Context, source string, extTypes ...map[string]string) (mods.Meta, error) {
	out, err := r.exec(ctx, source, invocation{Mode: "describe"}, nil, 30*time.Second, extTypes...)
	if err != nil {
		return mods.Meta{}, err
	}
	var m mods.Meta
	if err := json.Unmarshal(out, &m); err != nil {
		return mods.Meta{}, err
	}
	return m, nil
}
