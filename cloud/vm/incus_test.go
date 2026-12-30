package cloudvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestIncusLifecycle(t *testing.T) {
	// Exercise the wire adapter against scripted Incus responses, including
	// separate WebSocket pipes and async operation completion.
	const root = "/1.0"
	const vm = "/instances/cdrop-cloud-test"
	const vol = "/storage-pools/pool/volumes/custom/cdrop-cloud-test"
	const secret = "synthetic-bootstrap"
	type step struct {
		request  string
		response string
	}
	steps := []step{
		{"GET " + vm, "missing"},
		{"GET " + vol, "missing"},
		{"POST /storage-pools/pool/volumes/custom", "ok"},
		{"POST /instances", "async"},
		{"GET /operations/job/wait", "done"},
		{"PUT " + vm + "/state", "ok"},
		{"POST " + vm + "/exec", "probe"},
		{"GET /operations/probe/wait", "done"},
		{"POST " + vm + "/exec", "bootstrap"},
		{"GET /operations/bootstrap/wait", "done"},
		{"GET " + vm, "running"},
		{"PUT " + vm + "/state", "ok"},
		{"DELETE " + vm, "ok"},
		{"GET " + vol, "ok"},
		{"DELETE " + vol + "/snapshots/idle", "missing"},
		{"GET " + vol + "/snapshots/idle", "missing"},
		{"POST " + vol + "/snapshots", "ok"},
		{"GET " + vm, "missing"},
		{"GET " + vol, "ok"},
		{"POST /instances", "ok"},
		{"PUT " + vm + "/state", "ok"},
		{"POST " + vm + "/exec", "probe"},
		{"GET /operations/probe/wait", "done"},
		{"GET " + vm, "running"},
		{"PUT " + vm + "/state", "ok"},
		{"DELETE " + vm, "ok"},
		{"DELETE " + vol + "/snapshots/idle", "ok"},
		{"DELETE " + vol, "ok"},
	}
	queue := make(chan step, len(steps))
	for _, s := range steps {
		queue <- s
	}
	close(queue)
	input := make(chan string, 3)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("project") != "agents" {
			t.Error("missing project")
		}
		if strings.HasSuffix(r.URL.Path, "/websocket") {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.CloseNow()
			ctx := r.Context()
			switch r.URL.Query().Get("secret") {
			case "control":
				_, _, _ = c.Read(ctx)
			case "stdin":
				var b strings.Builder
				for {
					k, data, e := c.Read(ctx)
					if e != nil {
						t.Error(e)
						return
					}
					if k == websocket.MessageText {
						input <- b.String()
						break
					}
					b.Write(data)
				}
			case "stdout", "stderr":
				if r.URL.Query().Get("secret") == "stdout" {
					_ = c.Write(ctx, websocket.MessageBinary, []byte("ready"))
				}
				_ = c.Write(ctx, websocket.MessageText, nil)
			}
			return
		}
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b)+r.URL.String(), secret) {
			t.Error("bootstrap leaked into metadata")
		}
		s := <-queue
		if got := r.Method + " " + strings.TrimPrefix(r.URL.Path, root); got != s.request {
			t.Errorf("got %s want %s", got, s.request)
			w.WriteHeader(500)
			return
		}
		if s.request == "POST /instances" {
			var cfg struct {
				Type    string
				Devices map[string]map[string]string
			}
			if json.Unmarshal(b, &cfg) != nil || cfg.Type != "virtual-machine" || cfg.Devices["workspace"]["source"] != "cdrop-cloud-test" || cfg.Devices["workspace"]["path"] != "/workspace" {
				t.Error("invalid VM definition")
			}
		}
		switch s.response {
		case "missing":
			w.WriteHeader(404)
		case "running":
			fmt.Fprint(w, `{"type":"sync","metadata":{"status":"Running"}}`)
		case "async":
			fmt.Fprint(w, `{"type":"async","metadata":{"id":"job"}}`)
		case "done":
			fmt.Fprint(w, `{"type":"sync","metadata":{"status_code":200,"metadata":{"return":0}}}`)
		case "probe", "bootstrap":
			fmt.Fprintf(w, `{"type":"async","metadata":{"id":%q,"metadata":{"fds":{"control":"control","0":"stdin","1":"stdout","2":"stderr"}}}}`, s.response)
		default:
			fmt.Fprint(w, `{"type":"sync","metadata":{}}`)
		}
	}))
	defer server.Close()
	p := &incus{server.Client(), server.URL + root, "agents", "pool", "image"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	v, err := p.Wake(ctx, "cloud-test")
	check(t, err)
	out, err := v.Exec(ctx, []string{"/usr/local/bin/cdrop-guest"}, []byte(secret))
	check(t, err)
	if string(out) != "ready" || !v.Fresh() {
		t.Fatal("bootstrap failed")
	}
	check(t, p.Snapshot(ctx, "cloud-test"))
	_, err = p.Wake(ctx, "cloud-test")
	check(t, err)
	check(t, p.Delete(ctx, "cloud-test"))
	if len(queue) != 0 || len(input) != 3 || <-input != "" || <-input != secret || <-input != "" {
		t.Fatal("incomplete lifecycle or incorrect stdin")
	}
}

func TestIncusRevision(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.Header().Set("ETag", `"revision"`)
			fmt.Fprint(w, `{"type":"sync","metadata":{"description":"{\"Killed\":true}"}}`)
			return
		}
		if r.Header.Get("If-Match") != `"revision"` {
			t.Error("missing revision")
		}
		w.WriteHeader(http.StatusPreconditionFailed)
	}))
	defer server.Close()
	p := &incus{client: server.Client(), base: server.URL}
	s, rev, err := p.Load(t.Context(), "cloud-a")
	check(t, err)
	if !s.Killed || !errors.Is(p.Save(t.Context(), "cloud-a", s, rev), ErrConflict) {
		t.Fatal("failed conditional update")
	}
}
