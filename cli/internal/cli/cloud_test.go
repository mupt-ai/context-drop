package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/pool"
)

func TestCloudAgentCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CONTEXT_DROP_HOME", home)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/lab/extensions":
			w.Write([]byte(`[{"name":"demo","cloud":true,"connected":true}]`))
		case "/v1/lab/start":
			var req pool.StartRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Machine != "cloud.demo" || req.Kind != "demo" || req.Prompt != "fix" {
				t.Error(req)
			}
			w.Write([]byte(`{"id":"cloud.demo/job","sent":true,"status":"registered"}`))
		case "/v1/lab/read":
			w.Write([]byte(`{"agent":{"status":"idle"},"entries":[{"type":"user","text":"fix"},{"type":"assistant","text":"success"}]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	m := pool.Membership{Org: "lab", Machine: "laptop", Credential: "synthetic", Server: srv.URL}
	if err := pool.SaveMembership(home, m); err != nil {
		t.Fatal(err)
	}
	out, said, err := executeRoot(t, "start", "demo", "--name", "Fix Tests", "--prompt", "fix", "--wait", "--wait-timeout", "1s")
	if err != nil || !strings.Contains(said, "success") || strings.TrimSpace(out) != "cloud.demo/job" {
		t.Fatal(out, err)
	}
	if _, ok := onThisMachine(m, "cloud.demo/job"); ok {
		t.Fatal("local cloud id")
	}
}

func TestUnknownCloudAgentOffline(t *testing.T) {
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
	if _, _, err := executeRoot(t, "start", "claud", "--name", "Fix Tests"); err == nil || !strings.Contains(err.Error(), "unsupported agent") {
		t.Fatal(err)
	}
}

func TestCloudStartReportsBrokenMembership(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CONTEXT_DROP_HOME", home)
	path := pool.MembershipPath(home)
	if err := os.WriteFile(path, []byte("{invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeRoot(t, "start", "demo", "--name", "Fix Tests", "--prompt", "fix"); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatal(err)
	}
}
