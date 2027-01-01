package harnesses

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	agents "contextdrop.dev/context-drop/mods/agents/api"
	"contextdrop.dev/context-drop/sdk"
)

func TestInteractiveCaptureRequiresPlainOptedInPi(t *testing.T) {
	for _, tc := range []struct {
		kind      string
		args, env []string
	}{
		{"pi", nil, nil},
		{"pi", nil, []string{"CDROP_CAPTURE_TRANSCRIPT=1", "CDROP_CAPTURE_TRANSCRIPT=0"}},
		{"pi", []string{"--resume"}, []string{"CDROP_CAPTURE_TRANSCRIPT=1"}},
		{"claude", nil, []string{"CDROP_CAPTURE_TRANSCRIPT=1"}},
	} {
		r, dir := fakeRunner(t)
		r.Env = append(r.Env, tc.env...)
		w := agents.Work{Agent: agents.Agent{ID: "agent:a"}, Launch: agents.Launch{Kind: tc.kind, Args: tc.args, Dir: dir}, Token: "fake-agent"}
		cmd, err := r.Command(w)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		cmd.Stdout = &out
		_, cleanup, err := r.StartInteractive(t.Context(), cmd, w)
		if err != nil {
			t.Fatal(err)
		}
		err = cmd.Wait()
		cleanup()
		var got []string
		if err != nil || json.Unmarshal(out.Bytes(), &got) != nil || !slices.Equal(got, tc.args) {
			t.Fatalf("unexpected launch for %+v: %q, %v", tc, out.String(), err)
		}
	}
}

// Run the actual injected extension with synthetic Pi events. No harness,
// saved sessions, credentials, relay or provider are needed.
const fixturePi = `#!/usr/bin/env node
(async () => {
    const source = require('node:fs').readFileSync(process.argv[3], 'base64');
    const extension = await import('data:text/javascript;base64,' + source);
    const hooks = {};
    extension.default({on: (name, handler) => { hooks[name] = handler; }});
    function message(role, content) { hooks.message_end({message: {role, content}}); }
    hooks.session_start({reason: 'startup'}, {hasUI: true});
    hooks.agent_start();
    message('user', 'hello');
    message('assistant', [{type:'thinking', thinking:'private'}, {type:'toolCall', arguments:{key:'private'}}]);
    message('toolResult', 'private');
    message('assistant', [{type:'text', text:'one'}]);
    hooks.agent_settled({aborted: false});
    if (process.env.CASE === 'live') await new Promise(resolve => process.stdin.once('data', resolve));
    hooks.agent_start();
    message('user', [{type:'text', text:'again'}]);
    switch (process.env.CASE) {
        case 'switch':
            hooks.session_shutdown({reason:'resume'});
            hooks.session_start({reason:'resume'}, {hasUI:true});
            message('assistant', 'other session');
            break;
        case 'abort':
            message('assistant', 'unfinished');
            hooks.agent_settled({aborted:true});
            hooks.session_shutdown({reason:'quit'});
            return;
        case 'large': message('assistant', 'x'.repeat(128 * 1024)); break;
        case 'token': message('assistant', 'leak fake-agent'); break;
        default: message('assistant', [{type:'text', text:'two\n雪'}]);
    }
    hooks.agent_settled({aborted:false});
    if (process.env.CASE !== 'broken') hooks.session_shutdown({reason:'quit'});
})();
`

type captureRelay struct {
	last agents.ReportInput
	old  bool
}

func (r *captureRelay) Invoke(name string, b json.RawMessage) (json.RawMessage, error) {
	r.last = agents.ReportInput{}
	if err := json.Unmarshal(b, &r.last); err != nil {
		return nil, err
	}
	if r.old && r.last.Transcript != "" {
		return nil, &sdk.Error{Code: "invalid_input"}
	}
	return json.Marshal(agents.Agent{State: "stopping"})
}

func TestInteractivePiTranscript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires inherited file descriptors")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires Node")
	}
	path := filepath.Join(t.TempDir(), "pi")
	if err := os.WriteFile(path, []byte(fixturePi), 0700); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"live", "broken", "large", "switch", "abort", "token"} {
		t.Run(scenario, func(t *testing.T) {
			r := Runner{Binaries: map[string]string{"pi": path}, Env: []string{"PATH=" + os.Getenv("PATH"), "CASE=" + scenario, "CDROP_CAPTURE_TRANSCRIPT=1"}}
			w := agents.Work{Agent: agents.Agent{ID: "agent:a"}, Launch: agents.Launch{Kind: "pi"}, Token: "fake-agent"}
			cmd, err := r.Command(w)
			if err != nil {
				t.Fatal(err)
			}
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = os.Stderr
			tr, cleanup, err := r.StartInteractive(t.Context(), cmd, w)
			if err != nil {
				t.Fatal(err)
			}
			relay := new(captureRelay)
			const first = "user: hello\nassistant: one\n"
			if scenario == "live" {
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					_, err = tr.Report(relay, w.Agent.ID, "running")
					if err != nil || relay.last.TranscriptComplete {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if err != nil || relay.last.Transcript != first || !relay.last.TranscriptComplete {
					t.Errorf("running: %+v, %v", relay.last, err)
				}
				_, _ = stdin.Write([]byte("next"))
			}
			stdin.Close()
			err = cmd.Wait()
			cleanup()
			if err != nil {
				t.Fatal(err)
			}
			want := agents.ReportInput{ID: w.Agent.ID, State: "stopped"}
			if scenario == "live" {
				want.Transcript = first + "user: again\nassistant: two\n雪\n"
				want.TranscriptComplete = true
			}
			if _, err := tr.Report(relay, w.Agent.ID, "stopped"); err != nil || relay.last != want {
				t.Fatalf("final report: %+v, %v", relay.last, err)
			}
			if scenario == "live" {
				relay.old = true
				a, err := tr.Report(relay, w.Agent.ID, "running")
				if err != nil || a.State != "stopping" || relay.last.TranscriptComplete {
					t.Fatalf("legacy stop: %+v, %v", a, err)
				}
			}
		})
	}
}
