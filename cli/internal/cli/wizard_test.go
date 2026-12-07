package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
)

// screen is a terminal's output, kept so a test can wait for a page before it types.
type screen struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

// shows waits until text has been drawn. A page takes only the keys pressed once it is up.
func (s *screen) shows(t *testing.T, text string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		s.mu.Lock()
		drawn := strings.Contains(stripANSI(s.b.String()), text)
		s.mu.Unlock()
		if drawn {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%q was never drawn", text)
		}
	}
}

// An extension's wizard is setup's own pages: a checklist is checked with space and sent with tab, work
// runs under a spinner, and leaving a page is the one error extensions know.
func TestAnExtensionsWizardIsSetupsPages(t *testing.T) {
	keys, keyboard := io.Pipe()
	defer keyboard.Close()
	term := &screen{}
	ui := &tui{in: keys, out: term, cols: 80, rows: 24, wake: make(chan struct{}, 1)}
	var w extensions.Wizard = wizard{ui}
	defer w.Close()

	type picked struct {
		on  []bool
		err error
	}
	got := make(chan picked, 1)
	go func() {
		on, err := w.Pick("Which Machines?", "", []string{"laptop", "ci-runner", "devbox"}, nil)
		got <- picked{on, err}
	}()
	// Check the first, move past the second, check the third, and send.
	term.shows(t, "Which Machines?")
	io.WriteString(keyboard, " ")
	io.WriteString(keyboard, "\x1b[B")
	io.WriteString(keyboard, "\x1b[B")
	io.WriteString(keyboard, "x")
	io.WriteString(keyboard, "\t")
	if p := <-got; p.err != nil || !reflect.DeepEqual(p.on, []bool{true, false, true}) {
		t.Fatalf("picked %v, %v; want the first and third", p.on, p.err)
	}

	said := false
	err := w.Work("Making ops", func(_ context.Context, say func(...string)) error {
		say("An owner has to approve this.", "  https://example.com/approve")
		said = true
		return errors.New("the model did not answer")
	})
	if !said || err == nil || err.Error() != "the model did not answer" {
		t.Fatalf("work returned %v", err)
	}

	left := make(chan error, 1)
	go func() {
		_, err := w.Choose("Which Model?", "", []string{"Anthropic", "OpenAI"}, 0)
		left <- err
	}()
	term.shows(t, "Which Model?")
	io.WriteString(keyboard, "\x1b")
	if err := <-left; !errors.Is(err, extensions.ErrAborted) {
		t.Fatalf("leaving a page returned %v, want extensions.ErrAborted", err)
	}
}
