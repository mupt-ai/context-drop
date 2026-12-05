package sandbox

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fake serves the E2B control plane and one sandbox's envd, shaped like the
// real ones (frames copied from a live envd 0.12.1).
type fake struct {
	t *testing.T

	mu      sync.Mutex
	boxes   map[string]bool // id -> exists
	files   map[string][]byte
	signals []string // "pid:signal" from SendSignal
	start   startRequest

	// stream answers process.Process/Start: send writes one Connect envelope.
	stream func(send func(flags byte, msg string), done <-chan struct{})
}

func newFake(t *testing.T) (*E2B, *fake) {
	f := &fake{t: t, boxes: map[string]bool{}, files: map[string][]byte{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &E2B{Key: "k", API: srv.URL, envdURL: srv.URL}, f
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	if strings.HasPrefix(path, "/v2/") || strings.HasPrefix(path, "/sandboxes") {
		if r.Header.Get("X-API-Key") != "k" {
			http.Error(w, `{"code":401,"message":"bad key"}`, 401)
			return
		}
	} else if r.Header.Get("X-Access-Token") != "tok" {
		http.Error(w, "unauthorized", 401)
		return
	}
	switch {
	case r.Method == "POST" && path == "/v2/sandboxes":
		var body struct {
			TemplateID string            `json:"templateID"`
			Timeout    int               `json:"timeout"`
			AutoPause  bool              `json:"autoPause"`
			Metadata   map[string]string `json:"metadata"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.TemplateID != "base" || body.Timeout != 120 || !body.AutoPause || body.Metadata["agent"] != "cos" {
			f.t.Errorf("create body = %+v", body)
		}
		f.boxes["sbx1"] = true
		w.WriteHeader(201)
		io.WriteString(w, `{"sandboxID":"sbx1","templateID":"t","clientID":"c","envdVersion":"0.12.1","envdAccessToken":"tok","domain":null}`)
	case r.Method == "POST" && strings.HasPrefix(path, "/v2/sandboxes/") && strings.HasSuffix(path, "/connect"):
		id := strings.Split(path, "/")[3]
		if !f.boxes[id] {
			w.WriteHeader(404)
			io.WriteString(w, `{"code":404,"message":"Sandbox \"`+id+`\" doesn't exist"}`)
			return
		}
		w.WriteHeader(201)
		io.WriteString(w, `{"sandboxID":"`+id+`","envdAccessToken":"tok","domain":"eu.e2b.example"}`)
	case path == "/process.Process/Start":
		user, pass, _ := r.BasicAuth()
		if user != "user" || pass != "" || r.Header.Get("Content-Type") != "application/connect+json" {
			f.t.Errorf("start auth %q:%q, content type %q", user, pass, r.Header.Get("Content-Type"))
		}
		var head [5]byte
		io.ReadFull(r.Body, head[:])
		msg := make([]byte, binary.BigEndian.Uint32(head[1:]))
		io.ReadFull(r.Body, msg)
		json.Unmarshal(msg, &f.start)
		w.Header().Set("Content-Type", "application/connect+json")
		stream := f.stream
		f.mu.Unlock() // the stream may block; SendSignal must get through
		defer f.mu.Lock()
		stream(func(flags byte, msg string) {
			var h [5]byte
			h[0] = flags
			binary.BigEndian.PutUint32(h[1:], uint32(len(msg)))
			w.Write(h[:])
			io.WriteString(w, msg)
			w.(http.Flusher).Flush()
		}, r.Context().Done())
	case path == "/process.Process/SendSignal":
		var body struct {
			Process struct{ Pid int } `json:"process"`
			Signal  string            `json:"signal"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.signals = append(f.signals, strings.Join([]string{itoa(body.Process.Pid), body.Signal}, ":"))
		io.WriteString(w, "{}")
	case path == "/files" && r.Method == "POST":
		file, _, err := r.FormFile("file")
		if err != nil {
			f.t.Errorf("upload: %v", err)
			return
		}
		f.files[r.URL.Query().Get("path")], _ = io.ReadAll(file)
		io.WriteString(w, `[{"path":"`+r.URL.Query().Get("path")+`","type":"file"}]`)
	case path == "/files" && r.Method == "GET":
		data, ok := f.files[r.URL.Query().Get("path")]
		if !ok || r.URL.Query().Get("username") != "user" {
			w.WriteHeader(404)
			io.WriteString(w, `{"code":404,"message":"no such file"}`)
			return
		}
		w.Write(data)
	default:
		f.t.Errorf("unexpected %s %s", r.Method, path)
		w.WriteHeader(404)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestCreateConnectAndGone(t *testing.T) {
	e, _ := newFake(t)
	ctx := context.Background()

	b, err := e.Create(ctx, 2*time.Minute, map[string]string{"agent": "cos"})
	if err != nil {
		t.Fatal(err)
	}
	if b != (Box{ID: "sbx1", Domain: "e2b.app", Token: "tok"}) {
		t.Errorf("create = %+v", b)
	}

	b, err = e.Connect(ctx, "sbx1", time.Minute)
	if err != nil || b.Domain != "eu.e2b.example" || b.Token != "tok" {
		t.Errorf("connect = %+v, %v", b, err)
	}

	if _, err := e.Connect(ctx, "missing", time.Minute); !errors.Is(err, ErrGone) {
		t.Errorf("connect to a deleted sandbox: %v, want ErrGone", err)
	}
}

func TestRunDecodesStream(t *testing.T) {
	e, f := newFake(t)
	f.stream = func(send func(byte, string), _ <-chan struct{}) {
		send(0, `{"event":{"start":{"pid":1263}}}`)
		send(0, `{"event":{"data":{"stdout":"aGkK"}}}`)     // "hi\n"
		send(0, `{"event":{"keepalive":{}}}`)               // ignored
		send(0, `{"event":{"data":{"stderr":"ZXJyCg=="}}}`) // "err\n"
		send(0, `{"event":{"data":{"stdout":"Ynll"}}}`)     // "bye"
		send(0, `{"event":{"end":{"exitCode":3,"exited":true,"status":"exit status 3","error":"exit status 3"}}}`)
		send(flagEndStream, `{}`)
	}

	res, err := e.Run(context.Background(), Box{ID: "sbx1", Token: "tok"}, "make test", "", map[string]string{"CI": "1"}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if res != (Result{Stdout: "hi\nbye", Stderr: "err\n", ExitCode: 3}) {
		t.Errorf("result = %+v", res)
	}
	p := f.start.Process
	if p.Cmd != "/bin/bash" || strings.Join(p.Args, " ") != "-l -c make test" || p.Cwd != "/home/user" || p.Envs["CI"] != "1" {
		t.Errorf("started %+v", p)
	}
}

func TestRunTruncationKeepsEnd(t *testing.T) {
	e, f := newFake(t)
	f.stream = func(send func(byte, string), _ <-chan struct{}) {
		send(0, `{"event":{"start":{"pid":7}}}`)
		for i := 0; i < 50; i++ {
			send(0, `{"event":{"data":{"stdout":"MDEyMzQ1Njc4OQo="}}}`) // "0123456789\n"
		}
		send(0, `{"event":{"data":{"stdout":"ZW5kCg=="}}}`) // "end\n"
		send(0, `{"event":{"end":{"exited":true,"status":"exit status 0"}}}`)
		send(flagEndStream, `{}`)
	}

	res, err := e.Run(context.Background(), Box{Token: "tok"}, "seq", "/tmp", nil, 15)
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "0123456789\nend\n" || !res.Truncated || res.ExitCode != 0 || f.start.Process.Cwd != "/tmp" {
		t.Errorf("result = %+v", res)
	}
}

func TestRunEndStreamError(t *testing.T) {
	e, f := newFake(t)
	f.stream = func(send func(byte, string), _ <-chan struct{}) {
		send(flagEndStream, `{"error":{"code":"invalid_argument","message":"cwd '/nope' does not exist"}}`)
	}

	_, err := e.Run(context.Background(), Box{Token: "tok"}, "pwd", "/nope", nil, 0)
	if err == nil || !strings.Contains(err.Error(), "cwd '/nope' does not exist") {
		t.Errorf("err = %v", err)
	}
}

func TestRunTimeoutKillsProcess(t *testing.T) {
	e, f := newFake(t)
	f.stream = func(send func(byte, string), done <-chan struct{}) {
		send(0, `{"event":{"start":{"pid":42}}}`)
		send(0, `{"event":{"data":{"stdout":"YmVmb3JlCg=="}}}`) // "before\n"
		<-done
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	res, err := e.Run(ctx, Box{Token: "tok"}, "sleep 60", "", nil, 0)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	if res.Stdout != "before\n" {
		t.Errorf("kept %q", res.Stdout)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Join(f.signals, ",") != "42:SIGNAL_SIGKILL" {
		t.Errorf("signals = %v", f.signals)
	}
}

func TestFilesRoundTrip(t *testing.T) {
	e, _ := newFake(t)
	ctx := context.Background()
	b := Box{Token: "tok"}

	if err := e.WriteFile(ctx, b, "/home/user/notes/a.txt", []byte("hello\x00world")); err != nil {
		t.Fatal(err)
	}
	got, err := e.ReadFile(ctx, b, "/home/user/notes/a.txt", 0)
	if err != nil || string(got) != "hello\x00world" {
		t.Errorf("read = %q, %v", got, err)
	}
	got, err = e.ReadFile(ctx, b, "/home/user/notes/a.txt", 5)
	if !errors.Is(err, ErrTooLarge) || string(got) != "hello" {
		t.Errorf("capped read = %q, %v", got, err)
	}
	if _, err := e.ReadFile(ctx, b, "/home/user/missing", 0); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
}
