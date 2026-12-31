package harnesses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/modkit"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	"contextdrop.dev/context-drop/mods/harnesses/api"
)

// The child is the test executable itself. Capture argv before flag parsing.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_NATIVE_CHILD") == "yes" {
		if os.Getenv("CDROP_AGENT_ID") != "agent:a" || os.Getenv("CDROP_RELAY_TOKEN") != "fake-agent" ||
			os.Getenv("CDROP_RELAY_URL") != "https://relay.invalid" || os.Getenv("CDROP_MACHINE_ID") != "" {
			os.Exit(2)
		}
		if _, err := os.Stat("work-marker"); err != nil {
			os.Exit(3)
		}
		fmt.Fprint(os.Stderr, "fake-agent ")
		if err := json.NewEncoder(os.Stdout).Encode(os.Args[1:]); err != nil {
			os.Exit(4)
		}
		if slices.Contains(os.Args, "--wait") {
			time.Sleep(time.Minute)
		}
		if slices.Contains(os.Args, "--fail") {
			os.Exit(5)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeRunner(t *testing.T) (Runner, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/work-marker", nil, 0600); err != nil {
		t.Fatal(err)
	}
	r := Runner{RelayURL: "https://relay.invalid", Env: []string{"FAKE_NATIVE_CHILD=yes", "CDROP_MACHINE_ID=machine:m", "CDROP_RELAY_TOKEN=fake-machine"}, Binaries: map[string]string{}}
	for _, h := range api.Catalog() {
		r.Binaries[h.Kind] = exe
	}
	return r, dir
}

func TestNativeAdapters(t *testing.T) {
	if _, err := modkit.Define(Mod()); err != nil {
		t.Fatal(err)
	}
	r, dir := fakeRunner(t)
	flags := []string{"--model", "a b", "", "--model=two", "$(literal)", "雪"}
	const prompt = "-leading dash\nsecond line"
	for _, tc := range []struct{ kind, bin, mode string }{
		{"claude", "claude", "-p"}, {"codex", "codex", "exec"}, {"pi", "pi", "-p"}, {"opencode", "opencode", "run"}, {"antigravity", "agy", ""},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			l := agents.Launch{Kind: tc.kind, Dir: dir, Args: flags}
			if got, err := Argv(l); err != nil || !slices.Equal(got, append([]string{tc.bin}, flags...)) {
				t.Fatal(got, err)
			}
			l.Prompt = prompt
			want := append([]string{tc.mode}, flags...)
			want = append(want, "--", prompt)
			if tc.kind == "antigravity" {
				want = append(slices.Clone(flags), "-p", prompt)
			}
			cmd, err := r.Command(agents.Work{Agent: agents.Agent{ID: "agent:a"}, Launch: l, Token: "fake-agent"})
			if err != nil {
				t.Fatal(err)
			}
			b, err := cmd.Output()
			var got []string
			if err != nil || json.Unmarshal(b, &got) != nil || !slices.Equal(got, want) {
				t.Fatalf("argv %q, error %v, expected %q", b, err, want)
			}
		})
	}
	if _, err := Argv(agents.Launch{Kind: "unknown"}); err == nil {
		t.Fatal("accepted unknown harness")
	}
}

type machine struct {
	work     *agents.Work
	terminal chan agents.ReportInput
	once     sync.Once
}

func (m *machine) Invoke(name string, b json.RawMessage) (json.RawMessage, error) {
	switch name {
	case agents.PollMethod:
		work := m.work
		m.work = nil
		return json.Marshal(agents.PollResult{Work: work})
	case agents.ReportMethod:
		var in agents.ReportInput
		if err := json.Unmarshal(b, &in); err != nil {
			return nil, err
		}
		state := in.State
		if state == "running" && strings.Contains(in.Output, "--wait") {
			state = "stopping"
		}
		if in.State != "running" {
			m.once.Do(func() { m.terminal <- in })
		}
		return json.Marshal(agents.Agent{ID: in.ID, State: state})
	}
	return nil, errors.New("unexpected method")
}
func TestWorker(t *testing.T) {
	r, dir := fakeRunner(t)
	for _, tc := range []struct{ arg, state string }{{"--wait", "stopped"}, {"--fail", "failed"}, {"--exit", "stopped"}} {
		t.Run(tc.arg, func(t *testing.T) {
			m := &machine{terminal: make(chan agents.ReportInput, 1), work: &agents.Work{Agent: agents.Agent{ID: "agent:a"}, Token: "fake-agent", Launch: agents.Launch{Kind: "pi", Args: []string{tc.arg}, Dir: dir}}}
			w := Worker{Runner: r, Interval: 10 * time.Millisecond, Client: func(context.Context) modkit.Invoker { return m }}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- w.Run(ctx) }()
			select {
			case in := <-m.terminal:
				if in.ID != "agent:a" || in.State != tc.state || strings.Contains(in.Output, "fake-agent") || !strings.Contains(in.Output, tc.arg) || !strings.Contains(in.Output, "[redacted]") {
					t.Errorf("unexpected snapshot %+v", in)
				}
			case <-ctx.Done():
				t.Error("missing terminal report")
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}

func TestSnapshot(t *testing.T) {
	log := tail{token: []byte("fake-agent")}
	log.Write([]byte(strings.Repeat("雪", agents.MaxOutput) + "fake-"))
	if strings.Contains(log.snapshot(true), "fake-") {
		t.Fatal("partial credential")
	}
	log.Write([]byte("agent\x00\xffend"))
	s := log.snapshot(false)
	if len(s) > agents.MaxOutput || !utf8.ValidString(s) || !strings.HasSuffix(s, "[redacted]end") {
		t.Fatal("invalid tail")
	}
}
