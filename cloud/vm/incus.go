package cloudvm

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

type incus struct {
	client                     *http.Client
	base, project, pool, image string
}

// FromEnv returns nil,nil only when no provider settings are present.
func FromEnv() (*Manager, error) {
	env := func(name string) string { return os.Getenv("CONTEXT_DROP_VM_" + name) }
	if env("URL")+env("PROJECT")+env("POOL")+env("IMAGE")+env("CA")+env("CERT")+env("KEY") == "" {
		return nil, nil
	}
	u, err := url.Parse(env("URL"))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return nil, errors.New("CONTEXT_DROP_VM_URL must be an HTTPS origin")
	}
	name := regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]*$")
	if !name.MatchString(env("PROJECT")) || env("PROJECT") == "default" || !name.MatchString(env("POOL")) || !regexp.MustCompile("^[0-9a-f]{64}$").MatchString(env("IMAGE")) {
		return nil, errors.New("configure a dedicated VM project, pool and full local image fingerprint")
	}
	cert, err := tls.LoadX509KeyPair(env("CERT"), env("KEY"))
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(env("CA"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid VM CA certificate")
	}
	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
			RootCAs:      roots,
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return New(&incus{client, "https://" + u.Host + "/1.0", env("PROJECT"), env("POOL"), env("IMAGE")}), nil
}

type object map[string]any

var absent = errors.New("Incus resource missing")

type operation struct {
	ID       string
	Status   int `json:"status_code"`
	Metadata struct {
		Fds    map[string]string
		Return *int `json:"return"`
	}
}

func (p *incus) endpoint(path string) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return p.base + path + sep + "project=" + url.QueryEscape(p.project)
}

// request unwraps Incus's envelope. Never reflect provider error bodies
// (which may contain command metadata) into logs or user-visible errors.
func (p *incus) request(ctx context.Context, method, path string, in, out any, rev string) (string, error) {
	if !strings.HasSuffix(path, "/wait") {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return "", err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.endpoint(path), body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if rev != "" {
		req.Header.Set("If-Match", rev)
	}
	r, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	switch r.StatusCode {
	case 404:
		return "", absent
	case 409, 412:
		return "", ErrConflict
	}
	if r.StatusCode/100 != 2 {
		return "", fmt.Errorf("Incus %s %s: HTTP %d", method, path, r.StatusCode)
	}
	var envelope struct {
		Type     string
		Metadata json.RawMessage
	}
	if err = json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&envelope); err != nil {
		return "", err
	}
	if envelope.Type == "async" && out == nil {
		var op operation
		if err = json.Unmarshal(envelope.Metadata, &op); err != nil {
			return "", err
		}
		return "", p.wait(ctx, &op)
	}
	if envelope.Type != "sync" && envelope.Type != "async" {
		return "", errors.New("invalid Incus response")
	}
	if out != nil {
		err = json.Unmarshal(envelope.Metadata, out)
	}
	return r.Header.Get("ETag"), err
}

func (p *incus) wait(ctx context.Context, op *operation) error {
	if op.ID == "" {
		return errors.New("missing Incus operation")
	}
	_, err := p.request(ctx, "GET", "/operations/"+url.PathEscape(op.ID)+"/wait", nil, op, "")
	if err == nil && op.Status != 200 {
		return fmt.Errorf("Incus operation %s status %d", op.ID, op.Status)
	}
	return err
}

// Unattached profiles supply durable conditional writes without a separate
// database. The project must enable independent profiles and custom volumes.
const prefix = "cdrop-"

type profile struct{ Name, Description string }

func (p *incus) List(ctx context.Context) (map[string]State, error) {
	var profiles []profile
	_, err := p.request(ctx, "GET", "/profiles?recursion=1", nil, &profiles, "")
	if err != nil {
		return nil, err
	}
	result := map[string]State{}
	for _, pr := range profiles {
		if id, ok := strings.CutPrefix(pr.Name, prefix); ok {
			var s State
			if err = json.Unmarshal([]byte(pr.Description), &s); err != nil {
				return nil, err
			}
			result[id] = s
		}
	}
	return result, nil
}

func (p *incus) Load(ctx context.Context, id string) (State, string, error) {
	var pr profile
	var s State
	rev, err := p.request(ctx, "GET", "/profiles/"+prefix+id, nil, &pr, "")
	if errors.Is(err, absent) {
		return s, "", nil
	}
	if err != nil {
		return s, "", err
	}
	if rev == "" {
		return s, "", errors.New("missing profile ETag")
	}
	err = json.Unmarshal([]byte(pr.Description), &s)
	return s, rev, err
}

func (p *incus) Save(ctx context.Context, id string, s State, rev string) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	body := object{"description": string(b), "config": object{}, "devices": object{}}
	if rev == "" {
		body["name"] = prefix + id
		_, err = p.request(ctx, "POST", "/profiles", body, nil, "")
		// Older servers report duplicate profile creation as 500.
		if err != nil {
			if _, v, e := p.Load(ctx, id); e == nil && v != "" {
				return ErrConflict
			}
		}
	} else {
		_, err = p.request(ctx, "PUT", "/profiles/"+prefix+id, body, nil, rev)
	}
	return err
}

func (p *incus) volume(id string) string {
	return "/storage-pools/" + p.pool + "/volumes/custom/" + prefix + id
}

func (p *incus) change(ctx context.Context, method, path string, body any) error {
	// Finish an accepted mutation before releasing the lease, even when
	// the caller disconnects while Incus is still creating the instance.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if deadline, ok := ctx.Deadline(); ok && method != "GET" {
		var cancel context.CancelFunc
		// The manager reserves a minute after its four-minute operation.
		limit := min(4*time.Minute, time.Until(deadline)+25*time.Second)
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), limit)
		defer cancel()
	}
	_, err := p.request(ctx, method, path, body, nil, "")
	return err
}

func (p *incus) remove(ctx context.Context, path string) error {
	err := p.change(ctx, "DELETE", path, nil)
	if errors.Is(err, absent) {
		// A vanished async operation is not evidence the resource is gone.
		if e := p.change(ctx, "GET", path, nil); errors.Is(e, absent) {
			return nil
		}
	}
	return err
}

func (p *incus) status(ctx context.Context, path string) (string, error) {
	var vm struct{ Status string }
	_, err := p.request(ctx, "GET", path, nil, &vm, "")
	if errors.Is(err, absent) {
		return "", nil
	}
	if err == nil && vm.Status == "" {
		err = errors.New("missing instance status")
	}
	return vm.Status, err
}

func (p *incus) Wake(ctx context.Context, id string) (VM, error) {
	name := prefix + id
	path := "/instances/" + name
	status, err := p.status(ctx, path)
	if err != nil {
		return nil, err
	}
	if status == "" {
		err = p.change(ctx, "GET", p.volume(id), nil)
		if errors.Is(err, absent) {
			err = p.change(ctx, "POST", "/storage-pools/"+p.pool+"/volumes/custom", object{"name": name, "type": "custom", "content_type": "filesystem"})
		}
		if err != nil {
			return nil, err
		}
		err = p.change(ctx, "POST", "/instances", object{
			"name": name, "type": "virtual-machine", "profiles": []string{"default"},
			"source": object{"type": "image", "fingerprint": p.image},
			"config": object{"boot.autostart": "false", "limits.cpu": "2", "limits.memory": "2GiB"},
			"devices": object{
				"root":      object{"type": "disk", "path": "/", "pool": p.pool},
				"workspace": object{"type": "disk", "pool": p.pool, "source": name, "path": "/workspace"},
			},
		})
		if err != nil {
			return nil, err
		}
		status = "Stopped"
	}
	vm := &instance{p, path, status == "Stopped"}
	if vm.fresh {
		if err = p.change(ctx, "PUT", path+"/state", object{"action": "start", "stateful": false}); err != nil {
			return nil, err
		}
	} else if status != "Running" {
		return nil, fmt.Errorf("unexpected Incus VM state %q", status)
	}
	// The VM can report Running before incus-agent or virtiofs is ready.
	for {
		if _, err = vm.Exec(ctx, []string{"/bin/sh", "-ec", "mountpoint -q /workspace && test \"$(findmnt -n -o FSTYPE -T /run)\" = tmpfs && test \"$(wc -l </proc/swaps)\" -eq 1"}, nil); err == nil {
			return vm, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for workspace: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

func (p *incus) discard(ctx context.Context, id string, force bool) error {
	path := "/instances/" + prefix + id
	status, err := p.status(ctx, path)
	if err != nil || status == "" {
		return err
	}
	if status != "Stopped" {
		if err = p.change(ctx, "PUT", path+"/state", object{"action": "stop", "timeout": 60, "force": force, "stateful": false}); err != nil {
			return err
		}
	}
	return p.remove(ctx, path)
}

// Only the filesystem volume survives. It remains the writable head on wake,
// including changes made after the last successful snapshot.
func (p *incus) Snapshot(ctx context.Context, id string) error {
	if err := p.discard(ctx, id, false); err != nil {
		return err
	}
	path := p.volume(id)
	if err := p.change(ctx, "GET", path, nil); err != nil {
		if errors.Is(err, absent) {
			return nil
		}
		return err
	}
	if err := p.remove(ctx, path+"/snapshots/idle"); err != nil {
		return err
	}
	return p.change(ctx, "POST", path+"/snapshots", object{"name": "idle"})
}

func (p *incus) Delete(ctx context.Context, id string) error {
	if err := p.discard(ctx, id, true); err != nil {
		return err
	}
	path := p.volume(id)
	if err := p.remove(ctx, path+"/snapshots/idle"); err != nil {
		return err
	}
	return p.remove(ctx, path)
}

func (p *incus) Running(ctx context.Context, id string) (VM, error) {
	path := "/instances/" + prefix + id
	status, err := p.status(ctx, path)
	if err != nil {
		return nil, err
	}
	if status != "Running" {
		return nil, ErrAsleep
	}
	return &instance{p, path, false}, nil
}
