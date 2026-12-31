package harnesses

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/modkit"
	agents "contextdrop.dev/context-drop/mods/agents/api"
)

// Worker owns its child processes. Run it once per daemon with a factory
// that binds each relay call to the supplied context and machine credential.
type Worker struct {
	Runner   Runner
	Client   func(context.Context) modkit.Invoker
	Interval time.Duration
	OnError  func(error)
}

type tail struct {
	mu    sync.Mutex
	b     []byte
	token []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	// Redact before truncation, including tokens split across writes.
	if len(t.token) > 0 && bytes.Contains(t.b, t.token) {
		t.b = bytes.ReplaceAll(t.b, t.token, []byte("[redacted]"))
	}
	if len(t.b) > agents.MaxOutput {
		t.b = t.b[len(t.b)-agents.MaxOutput:]
	}
	return len(p), nil
}
func (t *tail) snapshot(running bool) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.b
	if running {
		// A write may have ended partway through the credential.
		for i := min(len(b), len(t.token)-1); i > 0; i-- {
			if bytes.HasSuffix(b, t.token[:i]) {
				b = b[:len(b)-i]
				break
			}
		}
	}
	return strings.ToValidUTF8(strings.ReplaceAll(string(b), "\x00", ""), "")
}

type process struct {
	cmd   *exec.Cmd
	done  chan error
	log   tail
	state string
}

func (r Runner) launch(ctx context.Context, w agents.Work) *process {
	p := &process{log: tail{token: []byte(w.Token)}, state: "failed"}
	cmd, err := r.Command(w)
	if err != nil {
		return p
	}
	cmd.Stdout = &p.log
	cmd.Stderr = &p.log
	cmd.WaitDelay = time.Second
	cleanup, err := r.Attach(ctx, cmd, w)
	if err != nil {
		return p
	}
	prepare(cmd)
	if err := cmd.Start(); err != nil {
		cleanup()
		return p
	}
	p.cmd = cmd
	p.state = "running"
	p.done = make(chan error, 1)
	go func() { err := cmd.Wait(); cleanup(); p.done <- err }()
	return p
}
func (p *process) update(stop bool) {
	if p.state != "running" {
		return
	}
	if stop {
		terminate(p.cmd)
		<-p.done
		p.state = "stopped"
		return
	}
	select {
	case err := <-p.done:
		p.state = "stopped"
		if err != nil {
			p.state = "failed"
		}
	default:
	}
}

func (p *process) report(client modkit.Invoker, id string) (bool, error) {
	p.update(false)
	a, err := agents.Report(client, agents.ReportInput{ID: id, State: p.state, Output: p.log.snapshot(p.state == "running")})
	if err != nil {
		var e *modkit.Error
		if errors.As(err, &e) && (e.Code == "denied" || e.Code == "not_found") {
			p.update(true)
			return true, err
		}
		return false, err
	}
	if a.State == "stopping" && p.state == "running" {
		p.update(true)
		return p.report(client, id)
	}
	return p.state != "running", nil
}

func (w Worker) Run(ctx context.Context) error {
	if w.Client == nil {
		return errors.New("missing machine client")
	}
	if w.Interval <= 0 {
		w.Interval = time.Second
	}
	ticker := time.NewTicker(w.Interval)
	defer ticker.Stop()
	children := map[string]*process{}
	defer func() {
		for _, p := range children {
			p.update(true)
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for id, p := range children {
			_, err := p.report(w.Client(cleanup), id)
			if err != nil && w.OnError != nil {
				w.OnError(err)
			}
		}
	}()
	for ctx.Err() == nil {
		client := w.Client(ctx)
		for id, p := range children {
			done, err := p.report(client, id)
			if err != nil && w.OnError != nil {
				w.OnError(err)
			}
			if done {
				delete(children, id)
			}
		}
		result, err := agents.PollWorker(client, slices.Collect(maps.Keys(children)))
		if err != nil {
			var e *modkit.Error
			if errors.As(err, &e) && e.Code == "denied" {
				return err
			}
			if w.OnError != nil {
				w.OnError(err)
			}
		} else if work := result.Work; work != nil {
			if ctx.Err() != nil {
				children[work.Agent.ID] = &process{state: "stopped"}
				return ctx.Err()
			}
			children[work.Agent.ID] = w.Runner.launch(ctx, *work)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return ctx.Err()
}
