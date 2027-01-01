package harnesses

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"contextdrop.dev/context-drop/modkit"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	"contextdrop.dev/context-drop/sdk"
)

//go:embed transcript.js
var piTranscript []byte

// Transcript holds only a settled conversation from this launch. A nil
// Transcript reports state alone, including when launching without capture.
type Transcript struct {
	mu          sync.Mutex
	text        string
	quit        bool
	unsupported bool
}

func (t *Transcript) Report(client modkit.Invoker, id, state string) (agents.Agent, error) {
	in := agents.ReportInput{ID: id, State: state}
	if t != nil {
		t.mu.Lock()
		if !t.unsupported && (state == "running" || (state == "stopped" && t.quit)) {
			in.Transcript = t.text
			in.TranscriptComplete = t.text != ""
		}
		t.mu.Unlock()
	}
	a, err := agents.Report(client, in)
	// Older relays reject the optional fields before dispatch. Preserve
	// stop handling there without replaying reports of uncertain outcome.
	var rejected *sdk.Error
	if in.TranscriptComplete && errors.As(err, &rejected) && rejected.Code == "invalid_input" {
		t.mu.Lock()
		t.unsupported = true
		t.mu.Unlock()
		return agents.Report(client, agents.ReportInput{ID: id, State: state})
	}
	return a, err
}

// StartInteractive is only for locally registered children. As with Start,
// call cleanup after Wait, before reading the final report. Never attach to
// arbitrary argv (including resume, management and extension overrides).
func (r Runner) StartInteractive(ctx context.Context, cmd *exec.Cmd, w agents.Work) (*Transcript, func(), error) {
	if envValue(r.Env, "CDROP_CAPTURE_TRANSCRIPT") != "1" || w.Launch.Kind != "pi" || len(cmd.Args) != 1 || len(cmd.ExtraFiles) != 0 || runtime.GOOS == "windows" {
		closeInbox, err := r.Start(ctx, cmd, w)
		return nil, closeInbox, err
	}
	dir, err := os.MkdirTemp("", "cdrop-pi-")
	if err != nil {
		return nil, nil, err
	}
	file := filepath.Join(dir, "transcript.js")
	if err := os.WriteFile(file, piTranscript, 0600); err != nil {
		os.RemoveAll(dir)
		return nil, nil, err
	}
	read, write, err := os.Pipe()
	if err != nil {
		os.RemoveAll(dir)
		return nil, nil, err
	}
	cmd.ExtraFiles = []*os.File{write}
	cmd.Args = append(cmd.Args, "--extension", file)
	closeInbox, err := r.Start(ctx, cmd, w)
	write.Close()
	if err != nil {
		read.Close()
		os.RemoveAll(dir)
		return nil, nil, err
	}
	t := new(Transcript)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer read.Close()
		t.collect(read, w.Token)
		// An invalid session stays disabled; don't break the child's writes.
		io.Copy(io.Discard, read)
	}()
	return t, func() {
		// A descendant retaining fd 3 must not prevent exit.
		timer := time.AfterFunc(time.Second, func() { read.Close() })
		<-done
		timer.Stop()
		closeInbox()
		os.RemoveAll(dir)
	}, nil
}

func (t *Transcript) publish(text string, quit bool) {
	t.mu.Lock()
	t.text, t.quit = text, quit
	t.mu.Unlock()
}

func (t *Transcript) collect(r io.Reader, token string) {
	var conversation strings.Builder
	var busy, answered bool
	s := bufio.NewScanner(r)
	s.Buffer(nil, 6*agents.MaxTranscript+128) // JSON escapes can expand a byte to six.
	for s.Scan() {
		var frame struct{ Event, Text string }
		if json.Unmarshal(s.Bytes(), &frame) != nil {
			break
		}
		switch frame.Event {
		case "busy":
			t.publish("", false)
			busy, answered = true, false
		case "user", "assistant":
			if !busy || (conversation.Len() == 0 && frame.Event != "user") || strings.ContainsRune(frame.Text, 0) || (token != "" && strings.Contains(frame.Text, token)) {
				t.publish("", false)
				return
			}
			conversation.WriteString(frame.Event + ": " + frame.Text + "\n")
			if conversation.Len() > agents.MaxTranscript {
				return
			}
			answered = frame.Event == "assistant" && strings.TrimSpace(frame.Text) != ""
		case "settled":
			if !busy || !answered {
				t.publish("", false)
				return
			}
			busy = false
			t.publish(conversation.String(), false)
		case "quit":
			if !busy && answered {
				t.publish(conversation.String(), true)
			}
			return
		default:
			t.publish("", false)
			return
		}
	}
	// EOF without a clean quit, an oversized frame or a broken pipe.
	t.publish("", false)
}
