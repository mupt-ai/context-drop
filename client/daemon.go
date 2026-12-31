package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/core"
)

func (s Store) socket(v Profile) string { return filepath.Join(s.dir, v.generation+".sock") }

// Serve owns the selected login's socket until cancellation or logout.
// The lock serializes concurrent lazy starts and protects stale socket cleanup.
func (s Store) Serve(ctx context.Context, server string) error {
	p, err := s.read()
	if err != nil {
		return err
	}
	v, err := p.profile(server)
	if err != nil {
		return err
	}
	return s.serve(ctx, v, 30*time.Second)
}
func (s Store) serve(ctx context.Context, v Profile, interval time.Duration) error {
	path := s.socket(v)
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	l, err := s.credential(v)
	if err != nil {
		return err
	}
	if info, statErr := os.Lstat(path); statErr == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return errors.New("daemon socket path is occupied")
		}
		if err = os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if len(path) >= len(syscall.RawSockaddrUnix{}.Path) {
		return errors.New("daemon socket path too long, choose a shorter CDROP_HOME")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err = os.Chmod(path, 0600); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	ready := make(chan *session)
	joined := make(chan struct{})
	go func() { defer close(joined); reconnect(ctx, v.Server, l, ready, interval) }()
	defer func() { stop(); <-joined }()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.credential(v); err != nil {
			stop()
			w.WriteHeader(403)
			return
		}
		if r.Method == "GET" && r.URL.Path == "/health" {
			w.WriteHeader(204)
			return
		}
		var in struct {
			Name  string
			Input json.RawMessage
		}
		if r.Method != "POST" || json.NewDecoder(http.MaxBytesReader(w, r.Body, maxFrame)).Decode(&in) != nil {
			w.WriteHeader(400)
			return
		}
		var q core.Request
		switch r.URL.Path {
		case "/discover":
			q.Op = "discover"
		case "/invoke":
			if in.Name == "" || len(in.Input) == 0 {
				w.WriteHeader(400)
				return
			}
			q = core.Request{Op: "invoke", Name: in.Name, Input: in.Input}
		default:
			w.WriteHeader(404)
			return
		}
		request, cancel := context.WithTimeout(r.Context(), 35*time.Second)
		defer cancel()
		var out core.Response
		out.Op = "result"
		select {
		case session := <-ready:
			result, err := session.request(request, q)
			out.Result = result
			if err != nil && !errors.As(err, &out.Error) {
				out.Error = &core.Error{Code: "unavailable", Message: err.Error()}
			}
		case <-time.After(6 * time.Second):
			out.Error = &core.Error{Code: "unavailable", Message: "waiting for relay connection"}
		case <-request.Done():
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	h := http.Server{Handler: handler, ReadTimeout: 5 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: 5 * time.Second}
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		defer h.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := s.credential(v); err != nil {
					return
				}
			}
		}
	}()
	err = h.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Local is a context-bound modkit.Invoker pinned to one private profile.
type Local struct {
	ctx  context.Context
	http *http.Client
}

func (s Store) Local(ctx context.Context, v Profile) (*Local, error) {
	if _, err := s.credential(v); err != nil {
		return nil, err
	}
	path := s.socket(v)
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	return &Local{ctx, &http.Client{Transport: transport, Timeout: 40 * time.Second, CheckRedirect: noRedirect}}, nil
}

func (l *Local) healthy(ctx context.Context) bool {
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://local/health", nil)
	resp, err := l.http.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 204
}

// Ensure starts cdrop as a detached daemon if this login has no listener.
func (s Store) Ensure(ctx context.Context, v Profile, executable string) (*Local, error) {
	local, err := s.Local(ctx, v)
	if err != nil {
		return nil, err
	}
	startup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if local.healthy(startup) {
		return local, nil
	}
	if err := startup.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(executable, "daemon", v.Server)
	cmd.Dir = s.dir
	cmd.Env = append(os.Environ(), "CDROP_HOME="+s.dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	_ = cmd.Process.Release()
	for !local.healthy(startup) {
		select {
		case <-startup.Done():
			return nil, fmt.Errorf("cannot start daemon, run cdrop daemon %s for details: %w", v.Server, startup.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	return local, nil
}

func (l *Local) Discover() (json.RawMessage, error) { return l.do("/discover", core.Request{}) }
func (l *Local) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	return l.do("/invoke", core.Request{Name: name, Input: input})
}
func (l *Local) do(path string, q core.Request) (json.RawMessage, error) {
	body, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(l.ctx, "POST", "http://local"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	resp, err := l.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("daemon HTTP %d", resp.StatusCode)
	}
	var out core.Response
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out) != nil {
		return nil, errors.New("invalid daemon reply")
	}
	if out.Error != nil {
		return nil, out.Error
	}
	if len(out.Result) == 0 {
		return nil, errors.New("missing daemon result")
	}
	return out.Result, nil
}
