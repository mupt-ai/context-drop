package orgserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type e2bMock func(*http.Request) *http.Response

func (f e2bMock) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }
func e2bReply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}
}

func e2bFrame(body string) string {
	return string(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(body)))) + body
}

// Run the exact command sent to envd in a temporary home with only fake
// checkout and CLI executables. Never inherit the developer's login or PATH.
func TestE2BLifecycle(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			for name, script := range map[string]string{
				"git":     `test "$8" = https://github.com/team/project.git && mkdir repo`,
				"timeout": `shift 3; exec "$@"`,
				kind:      `echo "$@"; cat; echo`,
			} {
				if err := os.WriteFile(filepath.Join(home, name), []byte("#!/bin/bash\n"+script+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			box := `{"sandboxID":"box1","envdAccessToken":"synthetic"}`
			locked, deleted := false, false
			p := &e2bCloud{kind: kind, repo: "team/project"}
			p.transport = e2bMock(func(r *http.Request) *http.Response {
				b, _ := io.ReadAll(r.Body)
				if r.URL.Host == "api.e2b.app" {
					switch r.Method + " " + r.URL.Path {
					case "POST /v2/sandboxes":
						var cfg struct {
							TemplateID                  string
							Timeout, CPUCount, MemoryMB int
							Network                     struct {
								AllowPublicTraffic bool
								AllowOut, DenyOut  []string
							}
						}
						if json.Unmarshal(b, &cfg) != nil || cfg.TemplateID != "cdrop-"+kind || cfg.Timeout != 900 || cfg.CPUCount != 2 || cfg.MemoryMB != 2048 || cfg.Network.AllowPublicTraffic || strings.Join(cfg.Network.AllowOut, ",") != "github.com" || strings.Join(cfg.Network.DenyOut, ",") != "0.0.0.0/0" {
							t.Fatalf("unsafe create %s", b)
						}
						return e2bReply(201, box)
					case "PUT /sandboxes/box1/network":
						if strings.TrimSpace(string(b)) != `{"allow_internet_access":false}` {
							t.Fatal(string(b))
						}
						locked = true
						return e2bReply(204, "")
					case "GET /sandboxes/box1":
						if !deleted {
							return e2bReply(200, box)
						}
						return e2bReply(404, "")
					case "DELETE /sandboxes/box1":
						if deleted {
							return e2bReply(404, "")
						}
						deleted = true
						return e2bReply(204, "")
					}
				}
				if r.URL.String() != "https://49983-box1.e2b.app/process.Process/Start" || r.Header.Get("X-Access-Token") != "synthetic" || len(b) < 5 || int(binary.BigEndian.Uint32(b[1:])) != len(b)-5 {
					t.Fatal(r.URL)
				}
				var start struct {
					Process struct {
						Cmd  string
						Args []string
					}
				}
				if json.Unmarshal(b[5:], &start) != nil || start.Process.Cmd != "/bin/bash" || len(start.Process.Args) != 6 {
					t.Fatal("invalid command")
				}
				if (start.Process.Args[3] == "checkout") == locked {
					t.Fatal("incorrect egress policy")
				}
				cmd := exec.CommandContext(r.Context(), "/bin/bash", start.Process.Args...)
				cmd.Dir = home
				cmd.Env = []string{"HOME=" + home, "PATH=" + home + ":/bin:/usr/bin"}
				out, err := cmd.Output()
				if err != nil {
					t.Fatalf("%s: %v", start.Process.Args[3], err)
				}
				return e2bReply(200, e2bFrame(`{"event":{"data":{"stdout":"`+base64.StdEncoding.EncodeToString(out)+`"}}}`)+e2bFrame(`{"event":{"end":{"exited":true}}}`))
			})
			ctx := t.Context()
			a := cloudAccount{}
			prompt := "--help $(touch bad) 'quoted'\nnext line"
			s, err := p.Start(ctx, a, cloudStart{Repo: p.repo, Prompt: prompt})
			if err != nil || s.ID != "box1" || s.Status != "working" {
				t.Fatal(s, err)
			}
			read := func() string {
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					got, err := p.Read(ctx, a, s.ID)
					if err != nil || got.Status == "failed" {
						t.Fatal(got, err)
					}
					if got.Status == "idle" {
						return got.Transcript
					}
					time.Sleep(10 * time.Millisecond)
				}
				t.Fatal("CLI timeout")
				return ""
			}
			if !strings.Contains(read(), prompt) {
				t.Fatal("prompt changed")
			}
			if err := p.Send(ctx, a, s.ID, "follow up"); err != nil {
				t.Fatal(err)
			}
			resume := map[string]string{"claude": "-p --continue", "codex": "exec resume --last -"}[kind]
			if out := read(); !strings.Contains(out, resume+"\nfollow up") || !strings.Contains(out, prompt) {
				t.Fatal(out)
			}
			if p.Stop(ctx, a, s.ID) != nil || !deleted || p.Stop(ctx, a, s.ID) != nil {
				t.Fatal("stop")
			}
			if got, err := p.Read(ctx, a, s.ID); err != nil || got.Status != "stopped" {
				t.Fatal(got, err)
			}
		})
	}
}

func TestE2BGuards(t *testing.T) {
	p := &e2bCloud{repo: "team/project", kind: "claude"}
	ctx := t.Context()
	a := cloudAccount{}
	valid := cloudStart{Repo: p.repo, Prompt: "review"}
	if _, err := p.Start(ctx, a, valid); err == nil {
		t.Fatal("missing transport")
	}
	p.transport = e2bMock(func(*http.Request) *http.Response { t.Fatal("unexpected request"); return nil })
	for _, in := range []cloudStart{{Repo: "other/project", Prompt: "review"}, {Repo: p.repo, Ref: "main", Prompt: "review"}, {Repo: p.repo, Environment: "custom", Prompt: "review"}, {Repo: p.repo, Prompt: strings.Repeat("x", 32769)}} {
		if _, err := p.Start(ctx, a, in); err == nil {
			t.Fatal("accepted invalid request")
		}
	}
	if _, err := p.Start(ctx, cloudAccount{Token: "forbidden"}, valid); err == nil {
		t.Fatal("accepted credentials")
	}
	if p.Stop(ctx, a, "../other") == nil || p.Send(ctx, a, "box1", "") == nil {
		t.Fatal("unsafe operation")
	}
	for _, body := range []string{"", e2bFrame(`{"event":{"end":{"exitCode":1,"exited":true}}}`), e2bFrame("bad"), string([]byte{0, 255, 255, 255, 255})} {
		if _, err := e2bOutput(bytes.NewBufferString(body)); err == nil {
			t.Fatal("invalid stream")
		}
	}
}

func TestE2BCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deleted := false
	p := &e2bCloud{kind: "codex", repo: "team/project", transport: e2bMock(func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/v2/sandboxes":
			return e2bReply(201, `{"sandboxID":"box2","envdAccessToken":"synthetic"}`)
		case "/process.Process/Start":
			cancel()
			return e2bReply(500, "private")
		case "/sandboxes/box2":
			deleted = r.Method == "DELETE" && r.Context().Err() == nil
		}
		return e2bReply(204, "")
	})}
	if _, err := p.Start(ctx, cloudAccount{}, cloudStart{Repo: p.repo, Prompt: "test"}); err != errE2B || !deleted {
		t.Fatal(err, deleted)
	}
}

func TestE2BSeparateStarts(t *testing.T) {
	ids := []string{"first", "second"}
	created := 0
	p := e2bCloud{kind: "claude", repo: "team/project", transport: e2bMock(func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/v2/sandboxes":
			id := ids[created]
			created++
			return e2bReply(201, `{"sandboxID":"`+id+`","envdAccessToken":"access-`+id+`"}`)
		case "/process.Process/Start":
			id := ids[created-1]
			if r.URL.Host != "49983-"+id+".e2b.app" || r.Header.Get("X-Access-Token") != "access-"+id {
				t.Fatal("cross-session request")
			}
			return e2bReply(200, e2bFrame(`{"event":{"end":{"exited":true}}}`))
		default:
			if r.Method != "PUT" || r.URL.Path != "/sandboxes/"+ids[created-1]+"/network" {
				t.Fatal(r.URL)
			}
			return e2bReply(204, "")
		}
	})}
	for _, id := range ids {
		got, err := p.Start(t.Context(), cloudAccount{}, cloudStart{Repo: p.repo, Prompt: "review"})
		if err != nil || got.ID != id {
			t.Fatal(got, err)
		}
	}
}
