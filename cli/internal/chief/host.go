package chief

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// A chief of staff runs on pi-durable, Pi's durable agent harness: a library that commits every step of
// a conversation to storage before it shows, so work a process died in the middle of is carried on with
// when the storage is opened again. host.mjs is the small program that opens one chief's storage
// with it. The server runs it as a child process and talks to it in JSON lines (see host.mjs).
//
// The host has no shell and no files of its own. Its tools are the ones in host.mjs, each a call to the
// org server, which checks it against what the chief was given and runs it (see tools.go): a chief
// with a computer gets a shell and files there, in its own E2B sandbox, never on the server.
//
// The host runs in Deno, as mods do, with only what it needs allowed (see command): pi-durable and what
// it depends on are other people's code, and nothing they do should reach the server's own files, another
// chief's conversation, or an address that is not the model's.
//
// The storage is a file on the server's disk, and the host sends each commit to the server before it
// makes it there, so the file is one server's copy of a conversation the database keeps (see keeper).

// keeper is what a host's storage is kept by: the server's side of what host.mjs calls the log.
type keeper interface {
	// open answers a host that has opened its file, which holds the commit seq, named id: with the
	// commits after it, or with what to start from instead when the file is not a beginning of the log.
	// restored says the file is the one the last answer gave.
	open(seq int64, id string, restored bool) (opened, error)
	// commit keeps one commit, which the host makes to its file only once this returns nil.
	commit(seq int64, id, data string) error
}

// opened is the server's answer to a host that opened its file.
type opened struct {
	Type string `json:"type"`
	// Replace, when not nil, is a copy of the storage to start from in place of the file, or empty to
	// start from nothing.
	Replace *string     `json:"replace,omitempty"`
	Entries []committed `json:"entries,omitempty"`
	Error   string      `json:"error,omitempty"`
}

// committed is one commit of the log.
type committed struct {
	Seq  int64  `json:"seq"`
	ID   string `json:"id"`
	Data string `json:"data"`
}

//go:embed host.mjs
var hostSource []byte

// launch is everything one chief's host is started with.
type launch struct {
	// Deno is the Deno executable, and Runtime the directory pi-durable is installed in (the one holding
	// its node_modules).
	Deno, Runtime string
	// Dir is the chief's directory: the host's working directory, and where its storage is. Cache is where
	// Deno keeps what it compiled.
	Dir, Cache string
	Model      Model
	Key        string
	// System is the system prompt.
	System string
	// Tools are the tools the agent gets.
	Tools []string
	// API, Org, and Token are how the tools reach the org server, and as whom.
	API, Org, Token string
}

// storeFile is the chief's pi-durable storage: one SQLite database.
func (l launch) storeFile() string { return filepath.Join(l.Dir, "session.sqlite") }

// prepare writes the host beside the chief's storage and links pi-durable's packages in, which is where
// what a file imports is looked for.
func (l launch) prepare() error {
	if err := os.MkdirAll(l.Dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(l.Dir, "host.mjs"), hostSource, 0o600); err != nil {
		return err
	}
	link, target := filepath.Join(l.Dir, "node_modules"), filepath.Join(l.Runtime, "node_modules")
	if cur, err := os.Readlink(link); err == nil && cur == target {
		return nil
	}
	_ = os.Remove(link)
	return os.Symlink(target, link)
}

// hostMemoryMB caps a host's JavaScript heap.
const hostMemoryMB = 384

// command runs the host in Deno's sandbox. It can read pi-durable and its own directory, write its own
// directory, and reach the org server and the model's endpoint. It cannot run a program, read the
// server's files or another chief's directory, load code from anywhere else, or reach any other address.
func (l launch) command(ctx context.Context, args ...string) *exec.Cmd {
	// Deno allows a path by where it really is.
	dir, runtime := realPath(l.Dir), realPath(l.Runtime)
	run := []string{"run", "--quiet", "--no-prompt", "--no-config", "--no-remote", "--cached-only", "--node-modules-dir=manual",
		"--allow-read=" + dir + "," + runtime, "--allow-write=" + dir,
		// Its environment is only what is set below.
		"--allow-env", "--v8-flags=--max-old-space-size=" + strconv.Itoa(hostMemoryMB)}
	var reach []string
	for _, addr := range []string{l.API, l.Model.endpoint()} {
		if u, err := url.Parse(addr); err == nil && u.Host != "" {
			reach = append(reach, u.Host)
		}
	}
	if len(reach) > 0 { // with no address named, the flag would allow every one
		run = append(run, "--allow-net="+strings.Join(reach, ","))
	}
	cmd := exec.CommandContext(ctx, l.Deno, append(append(run, filepath.Join(dir, "host.mjs")), args...)...)
	cmd.Dir = dir
	// Only what the host needs: nothing of the server's own environment, which holds its secrets.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "DENO_DIR=" + l.Cache, "DENO_NO_UPDATE_CHECK=1", "NO_COLOR=1",
		providers[l.Model.Provider].env + "=" + l.Key,
		"CHIEF_PROVIDER=" + l.Model.Provider, "CHIEF_MODEL=" + l.Model.Model, "CHIEF_BASE_URL=" + l.Model.BaseURL,
		"CHIEF_STORE=" + l.storeFile(), "CHIEF_SYSTEM=" + l.System, "CHIEF_TOOLS=" + strings.Join(l.Tools, ","),
		"CONTEXT_DROP_API=" + l.API, "CONTEXT_DROP_ORG=" + l.Org, "CONTEXT_DROP_TOKEN=" + l.Token}
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// check runs one short prompt with no tools and nothing stored, to find a wrong key, model, or endpoint
// when a chief is made rather than when someone first messages it.
func (l launch) check(ctx context.Context) error {
	if err := l.prepare(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := l.command(ctx, "--check")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return errors.New("the model did not answer within 90 seconds")
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(oneLine(msg, 400))
	}
	return nil
}

// proc is a running host.
type proc struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	// ready is closed once the host has opened the storage, and done when the process has exited.
	ready, done chan struct{}

	mu      sync.Mutex
	seq     int
	waiting map[string]chan record // what the server waits on, by the record's type and ID
	fatal   string
	stderr  []byte // the end of what the host logged
}

// record is one line from the host.
type record struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Error string `json:"error"`
	// Of a settled message: why its run ended with no answer.
	Failed string `json:"failed"`
	// Of a read.
	Entries []entry `json:"entries"`
	// Of an open, a commit, and a snapshot: the commit, and for an open whether the file is a copy the
	// server just gave.
	Seq      int64  `json:"seq"`
	Data     string `json:"data"`
	Restored bool   `json:"restored"`
}

// entry is one item of the transcript, as the host reads it out of pi-durable's.
type entry struct {
	Role   string    `json:"role"`
	Text   string    `json:"text"`
	Time   time.Time `json:"time"`
	Name   string    `json:"name"`
	Input  string    `json:"input"`
	Result string    `json:"result"`
	Failed bool      `json:"failed"`
}

// start runs the host on the chief's storage, kept by k, and carries on with whatever the last host left
// unfinished.
func (l launch) start(k keeper) (*proc, error) {
	if err := l.prepare(); err != nil {
		return nil, err
	}
	// The process outlives any one request, so it is stopped by stop, not by a context.
	cmd := l.command(context.Background())
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start the chief's host: %w", err)
	}
	p := &proc{cmd: cmd, stdin: stdin, ready: make(chan struct{}), done: make(chan struct{}), waiting: map[string]chan record{}}
	go p.log(stderr)
	go p.read(stdout, k)
	select {
	case <-p.ready:
		return p, nil
	case <-p.done:
		return nil, errors.New(p.exited())
	case <-time.After(60 * time.Second):
		p.stop()
		return nil, errors.New("the chief's host did not start within a minute")
	}
}

func (p *proc) log(r io.Reader) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		p.mu.Lock()
		p.stderr = append(p.stderr, buf[:n]...)
		if len(p.stderr) > 4096 {
			p.stderr = p.stderr[len(p.stderr)-4096:]
		}
		p.mu.Unlock()
		if err != nil {
			return
		}
	}
}

// read takes the host's records until it exits.
func (p *proc) read(r io.Reader, k keeper) {
	br := bufio.NewReaderSize(r, 1<<20)
	started := false
	for {
		line, err := br.ReadBytes('\n')
		var rec record
		if len(bytes.TrimSpace(line)) > 0 && json.Unmarshal(line, &rec) == nil {
			switch rec.Type {
			case "ready":
				if !started {
					started = true
					close(p.ready)
				}
			case "fatal":
				p.mu.Lock()
				p.fatal = rec.Error
				p.mu.Unlock()
			case "open":
				// The host waits for each of these two answers before it goes on, so they are given in turn.
				o, err := k.open(rec.Seq, rec.ID, rec.Restored)
				if o.Type = "opened"; err != nil {
					o = opened{Type: "opened", Error: err.Error()}
				}
				p.tell(o)
			case "commit":
				answer := map[string]string{"type": "committed"}
				if err := k.commit(rec.Seq, rec.ID, rec.Data); err != nil {
					answer["error"] = err.Error()
				}
				p.tell(answer)
			default:
				p.mu.Lock()
				ch := p.waiting[rec.Type+"|"+rec.ID]
				delete(p.waiting, rec.Type+"|"+rec.ID)
				p.mu.Unlock()
				if ch != nil {
					ch <- rec
				}
			}
		}
		if err != nil {
			break
		}
	}
	_ = p.cmd.Wait()
	close(p.done)
}

// tell writes the host one line.
func (p *proc) tell(v any) {
	line, _ := json.Marshal(v)
	p.mu.Lock()
	_, _ = p.stdin.Write(append(line, '\n'))
	p.mu.Unlock()
}

// exited says that the host stopped, and why if it said.
func (p *proc) exited() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	msg := "the chief's host stopped"
	if p.fatal != "" {
		return msg + ": " + oneLine(p.fatal, 400)
	}
	if tail := strings.TrimSpace(string(p.stderr)); tail != "" {
		msg += ": " + oneLine(tail, 400)
	}
	return msg
}

// ask sends one command and waits for the record that answers it: one of the type reply, with the
// command's ID.
func (p *proc) ask(ctx context.Context, reply string, cmd map[string]any) (record, error) {
	id, _ := cmd["id"].(string)
	if id == "" {
		p.mu.Lock()
		p.seq++
		id = strconv.Itoa(p.seq)
		p.mu.Unlock()
		cmd["id"] = id
	}
	ch := make(chan record, 1)
	p.mu.Lock()
	p.waiting[reply+"|"+id] = ch
	line, _ := json.Marshal(cmd)
	_, err := p.stdin.Write(append(line, '\n'))
	p.mu.Unlock()
	forget := func() {
		p.mu.Lock()
		delete(p.waiting, reply+"|"+id)
		p.mu.Unlock()
	}
	if err != nil {
		forget()
		return record{}, errors.New(p.exited())
	}
	select {
	case rec := <-ch:
		if rec.Error != "" {
			return rec, errors.New(rec.Error)
		}
		return rec, nil
	case <-p.done:
		return record{}, errors.New(p.exited())
	case <-ctx.Done():
		forget()
		return record{}, ctx.Err()
	}
}

// submit gives the agent one message and waits until it has finished with it: every model request and
// tool call that follows. id is the message's request ID: a message submitted again, as after the host
// or the server was stopped in the middle of it, is the same submission, carried on from where it was.
//
// failed is why the run ended with no answer, such as the model's provider refusing the key. When ctx
// ends first the run goes on; abort stops it.
func (p *proc) submit(ctx context.Context, id, text string) (failed string, err error) {
	rec, err := p.ask(ctx, "settled", map[string]any{"type": "submit", "id": id, "text": text})
	return rec.Failed, err
}

// abort stops the run in progress.
func (p *proc) abort() { p.tell(map[string]string{"type": "abort"}) }

// transcript reads the conversation's last entries.
func (p *proc) transcript(ctx context.Context) ([]agents.Message, error) {
	rec, err := p.ask(ctx, "entries", map[string]any{"type": "read", "limit": 400})
	if err != nil {
		return nil, err
	}
	msgs := make([]agents.Message, 0, len(rec.Entries))
	for _, e := range rec.Entries {
		m := agents.Message{Role: e.Role, Text: e.Text, Time: e.Time}
		if e.Role == "tool" {
			m.Tool = &agents.Tool{Name: e.Name, Input: e.Input, Result: e.Result, Failed: e.Failed}
		}
		msgs = append(msgs, m)
	}
	return msgs, nil
}

// snapshot writes a copy of the storage to path, whole even while a run is writing to it, and returns
// the commit the copy holds.
func (p *proc) snapshot(ctx context.Context, path string) (seq int64, err error) {
	_ = os.Remove(path)
	rec, err := p.ask(ctx, "snapshot", map[string]any{"type": "snapshot", "path": path})
	return rec.Seq, err
}

// stop ends the process: the host is told to close the storage, whose last commits the server still
// takes, and is killed if it does not. Closing is not a crash: what was running is carried on with by
// the next host.
func (p *proc) stop() {
	p.tell(map[string]string{"type": "stop"})
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
	_ = p.stdin.Close()
}

func (p *proc) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// realPath is path with its symbolic links followed, or path itself when that fails.
func realPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// oneLine squeezes s onto one line of at most n characters.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
