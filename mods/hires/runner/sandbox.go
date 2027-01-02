package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/mods/hires/api"
)

const (
	sandboxMethod   = "sandbox.exec"
	sandboxTarget   = "js"
	sandboxContract = `
For sandbox.exec, target js, supply up to 8192 bytes of JavaScript in text. Use print(value) for output (8192 bytes maximum). Each call starts empty, offline, without files or credentials. Do not include secrets. sandbox_failed gives no result.`
)

// This is an operator capability, not a relay grant.
// Neither the runtime nor the module nor their options come from a turn.
type sandbox struct {
	sender, runtime, module, digest string
	remote                          *workspace
}

func configureSandbox(ctx context.Context, get func(string) string) (*sandbox, error) {
	mode := get("HIRE_SANDBOX")
	b := &sandbox{
		sender: get("HIRE_SANDBOX_SENDER"), runtime: get("HIRE_SANDBOX_WASMTIME"),
		module: get("HIRE_SANDBOX_MODULE"), digest: get("HIRE_SANDBOX_SHA256"),
	}
	id, key := get("HIRE_E2B_SANDBOX_ID"), get("HIRE_E2B_API_KEY")
	template, dir := get("HIRE_E2B_TEMPLATE_ID"), get("HIRE_E2B_STATE_DIR")
	var managed *workspaceState
	if mode == "e2b-managed" {
		if id != "" || !workspaceID.MatchString(template) || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
			return nil, errLifecycle
		}
		managed = &workspaceState{Template: template, dir: dir}
	} else if template != "" || dir != "" {
		return nil, errLifecycle
	}
	if mode == "" && *b == (sandbox{}) && id == "" && key == "" {
		return nil, nil
	}
	if !regexp.MustCompile(`^person:[a-zA-Z0-9_.-]{1,128}$`).MatchString(b.sender) {
		return nil, errors.New("invalid HIRE_SANDBOX_SENDER")
	}
	if (mode == "e2b" || managed != nil) && b.runtime == "" && b.module == "" && b.digest == "" {
		remote, err := newWorkspace(get("HIRE_ID"), b.sender, id, key, managed)
		if err != nil {
			return nil, err
		}
		b.remote = remote
		return b, nil
	}
	if mode != "wasmtime" || id != "" || key != "" || (runtime.GOOS != "linux" && runtime.GOOS != "darwin") ||
		!filepath.IsAbs(b.runtime) || !filepath.IsAbs(b.module) || len(b.digest) != 64 {
		return nil, errors.New("invalid HIRE_SANDBOX configuration")
	}
	// Reject incompatible CLI flags and broken interpreters before claiming work.
	obs, err := b.execute(ctx, `print(6 * 7)`)
	if err != nil || strings.TrimSpace(obs.Text) != "42" {
		return nil, errors.New("hire sandbox startup check failed")
	}
	return b, nil
}

// Open once per invocation. Give Wasmtime the checked descriptor, not a
// pathname it would have to resolve again. Never accept precompiled native code.
func (b *sandbox) openModule() (*os.File, error) {
	f, err := os.Open(b.module)
	if err != nil {
		return nil, err
	}
	if !b.matchesModule(f) {
		f.Close()
		return nil, errors.New("invalid sandbox module")
	}
	return f, nil
}

func (b *sandbox) matchesModule(f *os.File) bool {
	const maxSize = 16 << 20
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSize {
		return false
	}
	var header [8]byte
	if _, err := f.ReadAt(header[:], 0); err != nil || string(header[:]) != "\x00asm\x01\x00\x00\x00" {
		return false
	}
	h := sha256.New()
	_, err = io.CopyN(h, io.NewSectionReader(f, 0, info.Size()), info.Size())
	return err == nil && hex.EncodeToString(h.Sum(nil)) == b.digest
}

func (b *sandbox) execute(ctx context.Context, script string) (api.Observation, error) {
	if err := ctx.Err(); err != nil {
		return api.Observation{}, err
	}
	if b.remote != nil {
		return b.remote.execute(ctx, script)
	}
	module, err := b.openModule()
	if err != nil {
		return api.Observation{}, errors.New("sandbox module unavailable")
	}
	defer module.Close()
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// WASI Preview 1 defaults: stdio only. No directory preopens, inherited
	// environment, listeners, network, plugins, config file or guest arguments.
	cmd := exec.CommandContext(call, b.runtime, "run", "-C", "cache=n",
		"-W", "fuel=50000000", "-W", "max-memory-size=33554432",
		"-W", "max-table-elements=10000", "/dev/fd/3")
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.ExtraFiles = []*os.File{module}
	cmd.Stdin = strings.NewReader(script)
	out := &sandboxOutput{cancel: cancel}
	cmd.Stdout = out
	// Leave stderr on the null device; CLI diagnostics are never model data.
	err = cmd.Run()
	if ctx.Err() != nil {
		return api.Observation{}, ctx.Err()
	}
	if err != nil || call.Err() != nil || !utf8.Valid(out.data.Bytes()) || bytes.IndexByte(out.data.Bytes(), 0) >= 0 {
		return api.Observation{Status: "sandbox_failed"}, nil
	}
	return api.Observation{Status: "ok", Text: out.data.String()}, nil
}

type sandboxOutput struct {
	data   bytes.Buffer
	cancel context.CancelFunc
}

func (o *sandboxOutput) Write(p []byte) (int, error) {
	if len(p) > 8192-o.data.Len() {
		o.cancel()
		return 0, errors.New("sandbox output limit")
	}
	return o.data.Write(p)
}
