package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

const idleSeconds = 300

var errLifecycle = errors.New("managed workspace unavailable; check configuration, exclusive state directory and provider binding (see WORKSPACE.md)")

// One directory per workspace, never recycled. Only operator commands write it.
// A pending request is not a lease: it never expires into permission to create.
type workspaceState struct {
	dir                                          string
	Template, Binding, Request, SandboxID, Phase string
}

func (m *workspaceState) path() string { return filepath.Join(m.dir, "workspace.json") }

func (w *workspace) lock() (*os.File, error) {
	m := w.managed
	info, err := os.Lstat(m.dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errLifecycle
	}
	dir, err := os.Open(m.dir)
	if err != nil {
		return nil, errLifecycle
	}
	opened, err := dir.Stat()
	if err != nil || !os.SameFile(info, opened) || !lockWorkspaceDir(dir) {
		dir.Close()
		return nil, errLifecycle
	}
	return dir, nil
}

func (w *workspace) loadState() error {
	m := w.managed
	info, err := os.Lstat(m.path())
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 4096 {
		return errLifecycle
	}
	data, err := os.ReadFile(m.path())
	var state workspaceState
	if err != nil || json.Unmarshal(data, &state) != nil || state.Binding != w.binding || state.Template != m.Template || len(state.Request) != 32 {
		return errLifecycle
	}
	if _, err := hex.DecodeString(state.Request); err != nil {
		return errLifecycle
	}
	if state.Phase == "pending" {
		if state.SandboxID != "" {
			return errLifecycle
		}
	} else if !workspaceID.MatchString(state.SandboxID) {
		return errLifecycle
	}
	state.dir = m.dir
	*m = state
	w.id = m.SandboxID
	return nil
}

// Flush both the record and directory entry before any provider mutation.
func (m *workspaceState) save(dir *os.File) error {
	f, err := os.CreateTemp(m.dir, ".workspace-*")
	if err != nil {
		return errLifecycle
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(m)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return errLifecycle
	}
	if os.Rename(f.Name(), m.path()) != nil || dir.Sync() != nil {
		return errLifecycle
	}
	return nil
}

// Keep the directory locked through the worker's entire claim loop, including
// idle periods. An operator cannot delete a VM underneath an active worker.
func (w *workspace) attach() (*os.File, error) {
	dir, err := w.lock()
	if err != nil {
		return nil, err
	}
	if w.loadState() != nil || w.managed.Phase != "bound" {
		dir.Close()
		return nil, errLifecycle
	}
	return dir, nil
}

func (d *sandboxDetail) usable() bool {
	return d != nil && (d.State == "paused" || (d.State == "running" && d.EnvdAccessToken != ""))
}

func (w *workspace) operate(ctx context.Context, args []string) error {
	dir, err := w.lock()
	if err != nil {
		return err
	}
	defer dir.Close()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	m := w.managed
	switch {
	case len(args) == 1 && args[0] == "workspace-provision":
		// Require a pristine directory, even after a crash during the first write.
		entries, err := dir.ReadDir(1)
		if len(entries) != 0 || !errors.Is(err, io.EOF) {
			return errLifecycle
		}
		var nonce [16]byte
		rand.Read(nonce[:])
		m.Request = hex.EncodeToString(nonce[:])
		m.Binding = w.binding
		m.Phase = "pending"
		if err := m.save(dir); err != nil {
			return err
		}
		payload := map[string]any{
			"templateID": m.Template, "timeout": idleSeconds, "autoPause": true, "autoResume": map[string]bool{"enabled": false},
			"allow_internet_access": false, "network": map[string]bool{"allowPublicTraffic": false},
			"metadata": map[string]string{"cdrop_workspace": w.binding, "cdrop_request": m.Request},
		}
		var created struct{ SandboxID string }
		if w.control(ctx, "POST", "/v2/sandboxes", payload, &created) != 201 || !workspaceID.MatchString(created.SandboxID) {
			return errLifecycle
		}
		w.id = created.SandboxID
	case len(args) == 2 && args[0] == "workspace-recover" && workspaceID.MatchString(args[1]):
		if w.loadState() != nil || m.Phase != "pending" {
			return errLifecycle
		}
		w.id = args[1]
	case len(args) == 2 && args[0] == "workspace-delete":
		if w.loadState() != nil || (m.Phase != "bound" && m.Phase != "deleting") || args[1] != w.id || !w.inspect(ctx).usable() {
			return errLifecycle
		}
		m.Phase = "deleting"
		if m.save(dir) != nil || w.control(ctx, "DELETE", "/sandboxes/"+w.id, nil, nil) != 204 {
			return errLifecycle
		}
		m.Phase = "deleted"
		return m.save(dir)
	default:
		return errLifecycle
	}
	if !w.inspect(ctx).usable() {
		return errLifecycle
	}
	m.SandboxID = w.id
	m.Phase = "bound"
	return m.save(dir)
}
