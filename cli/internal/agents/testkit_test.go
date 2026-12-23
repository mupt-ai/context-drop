package agents

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeHost is a home directory plus a scripted process table and command runner.
type fakeHost struct {
	mu       sync.Mutex
	t        *testing.T
	home     string
	procs    map[int]Process
	open     map[string][]int
	cwds     map[int]string
	commands [][]string
	extraEnv [][]string
	stdin    []string
	respond  func(args []string) ([]byte, error)
	vars     map[string]string
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	return &fakeHost{t: t, home: t.TempDir(), procs: map[int]Process{}, open: map[string][]int{}, cwds: map[int]string{}}
}

func (h *fakeHost) env() *Env {
	run := func(_ context.Context, extra []string, stdin []byte, name string, args ...string) ([]byte, error) {
		h.mu.Lock() // Locate reads the multiplexers concurrently
		defer h.mu.Unlock()
		h.commands = append(h.commands, append([]string{name}, args...))
		h.extraEnv = append(h.extraEnv, extra)
		h.stdin = append(h.stdin, string(stdin))
		if h.respond != nil {
			return h.respond(append([]string{name}, args...))
		}
		return nil, nil
	}
	return &Env{
		Home:     h.home,
		Hostname: "testhost",
		Run: func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
			return run(ctx, nil, stdin, name, args...)
		},
		RunEnv:    run,
		Processes: func(context.Context) (map[int]Process, error) { return h.procs, nil },
		OpenFiles: func(_ context.Context, paths []string) (map[string][]int, error) {
			out := map[string][]int{}
			for _, p := range paths {
				if pids, ok := h.open[p]; ok {
					out[p] = pids
				}
			}
			return out, nil
		},
		Cwds: func(context.Context, []int) (map[int]string, error) { return h.cwds, nil },
		Getenv: func(key string) string {
			if key == "CONTEXT_DROP_HOME" {
				return filepath.Join(h.home, ".context-drop")
			}
			return h.vars[key]
		},
	}
}

// typing is the commands run and their stdin, without the ones that read a pane's screen before typing.
func (h *fakeHost) typing() (commands [][]string, stdin []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, cmd := range h.commands {
		if line := strings.Join(cmd, " "); strings.Contains(line, " capture") || strings.Contains(line, " pane read ") {
			continue
		}
		commands, stdin = append(commands, cmd), append(stdin, h.stdin[i])
	}
	return commands, stdin
}

func (h *fakeHost) write(rel string, content string) string {
	h.t.Helper()
	path := filepath.Join(h.home, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
	return path
}

func jsonl(rows ...any) string {
	var b strings.Builder
	for _, r := range rows {
		data, _ := json.Marshal(r)
		b.Write(data)
		b.WriteByte('\n')
	}
	return b.String()
}

// renderMessages writes each message as role:text, a compaction as compacted(trigger):summary, or a tool
// call as tool:name|input|result|failed.
func renderMessages(msgs []Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Tool != nil {
			out = append(out, fmt.Sprintf("tool:%s|%s|%s|%t", m.Tool.Name, m.Tool.Input, m.Tool.Result, m.Tool.Failed))
			continue
		}
		if m.Role == "compacted" {
			out = append(out, "compacted("+m.Trigger+"):"+m.Text)
			continue
		}
		out = append(out, m.Role+":"+m.Text)
	}
	return out
}

// shortSocketDir returns a directory short enough for a unix socket path.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "cdt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// serveOnce accepts one connection, records every line, and optionally replies.
func serveOnce(t *testing.T, path, reply string) <-chan []string {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []string, 1)
	go func() {
		conn, err := ln.Accept()
		ln.Close() // release the path before reporting, so a follow-up listener can bind it
		if err != nil {
			got <- nil
			return
		}
		defer conn.Close()
		var lines []string
		reader := bufio.NewReader(conn)
		for {
			line, err := reader.ReadString('\n')
			if strings.TrimSpace(line) != "" {
				lines = append(lines, strings.TrimSpace(line))
				if reply != "" {
					conn.Write([]byte(reply + "\n"))
				}
			}
			if err != nil || reply != "" {
				break
			}
		}
		got <- lines
	}()
	return got
}
