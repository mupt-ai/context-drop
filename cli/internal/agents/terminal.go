package agents

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/creack/pty"
)

// terminal is where an agent's screen is read and typed into: the pane it runs in, or, for a Claude Code
// in the background, one of our own that attaches to it for as long as this takes.
type terminal interface {
	screen(ctx context.Context) (string, error)
	paste(ctx context.Context, text string) error
	press(ctx context.Context, key string) error // "enter" or "escape"
	close()
}

var errNoTerminal = errors.New("no terminal to reach this agent through")

// screenLines is how much of a screen is read, and attachRows and attachCols the size of our own terminal.
const (
	screenLines = 60
	attachRows  = 50
	attachCols  = 160
)

func terminalOf(ctx context.Context, env *Env, s Session) (terminal, error) {
	// A background session is in no pane, though the process that runs it may have been started from one.
	if s.job != "" {
		if env.Attach == nil {
			return nil, errNoTerminal
		}
		rw, err := env.Attach(env.Bin("claude"), "attach", s.job)
		if err != nil {
			return nil, err
		}
		return attach(rw), nil
	}
	at, err := livePane(ctx, env, s)
	if err != nil {
		return nil, errNoTerminal
	}
	return paneTerminal{env, at}, nil
}

type paneTerminal struct {
	env *Env
	at  Location
}

func (p paneTerminal) screen(ctx context.Context) (string, error) {
	raw, err := muxes[p.at.Mux].capture(ctx, p.env, p.at, screenLines)
	if err != nil {
		return "", errors.New("could not read the " + p.at.Mux + " screen")
	}
	return paneText(raw, p.at.Pane, screenLines, peekBytes), nil
}

func (p paneTerminal) paste(ctx context.Context, text string) error {
	return muxes[p.at.Mux].paste(ctx, p.env, p.at, text)
}

func (p paneTerminal) press(ctx context.Context, key string) error {
	return muxes[p.at.Mux].press(ctx, p.env, p.at, key)
}

func (paneTerminal) close() {}

// ttyKeys are what a terminal sends for the keys pressed on ours.
var ttyKeys = map[string]string{"enter": "\r", "escape": "\x1b"}

// attached is a terminal of our own showing a background session. Closing it leaves the session running.
type attached struct {
	rw  io.ReadWriteCloser
	out chan []byte
}

// A screen has been drawn once nothing more comes for screenQuiet. One that animates never goes quiet, so
// it is read screenDrawn after it starts; screenWait is how long it has to start.
var (
	screenQuiet = 700 * time.Millisecond
	screenDrawn = 2 * time.Second
	screenWait  = 8 * time.Second
)

func attach(rw io.ReadWriteCloser) *attached {
	a := &attached{rw: rw, out: make(chan []byte, 64)}
	go func() {
		defer close(a.out)
		for {
			buf := make([]byte, 32<<10)
			n, err := rw.Read(buf)
			if n > 0 {
				a.out <- buf[:n]
			}
			if err != nil {
				return
			}
		}
	}()
	return a
}

func (a *attached) screen(ctx context.Context) (string, error) {
	var seen []byte
	var painted <-chan time.Time
	quiet := screenWait
	done := func() (string, error) {
		return paneText(drawn(string(seen), attachRows, attachCols), "", screenLines, peekBytes), nil
	}
	for {
		select {
		case b, ok := <-a.out:
			if !ok {
				return "", errors.New("could not attach to the background session")
			}
			if painted == nil {
				painted = time.After(screenDrawn)
			}
			seen = append(seen, b...)
			quiet = screenQuiet
		case <-time.After(quiet):
			if seen == nil {
				return "", errors.New("the background session showed nothing")
			}
			return done()
		case <-painted:
			return done()
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func (a *attached) paste(_ context.Context, text string) error {
	_, err := io.WriteString(a.rw, pasteStart+text+pasteEnd)
	return err
}

func (a *attached) press(ctx context.Context, key string) error {
	if _, err := io.WriteString(a.rw, ttyKeys[key]); err != nil {
		return err
	}
	// Leave it a moment to be read before the terminal goes.
	select {
	case <-ctx.Done():
	case <-time.After(submitPause):
	}
	return nil
}

func (a *attached) close() {
	_ = a.rw.Close()
	for range a.out {
	}
}

// ptyProcess is a program on a terminal of its own.
type ptyProcess struct {
	*os.File
	cmd *exec.Cmd
}

func (p ptyProcess) Close() error {
	_ = p.cmd.Process.Signal(syscall.SIGHUP)
	kill := time.AfterFunc(3*time.Second, func() { _ = p.cmd.Process.Kill() })
	defer kill.Stop()
	_ = p.cmd.Wait()
	return p.File.Close()
}

func attachPTY(name string, args ...string) (io.ReadWriteCloser, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: attachRows, Cols: attachCols})
	if err != nil {
		return nil, err
	}
	return ptyProcess{f, cmd}, nil
}

// emptyInput is Claude Code's input box with nothing in it.
var emptyInput = regexp.MustCompile(`(?m)^─{10,}.*\n[❯>][\t \x{a0}]*\n─{10,}`)

// inputLines is how much of the end of a screen Claude Code's input box is in.
const inputLines = 20

// pasted is text as it is pasted into an input box: its lines kept, and nothing in it that could end the
// paste or act as a key.
func pasted(text string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ReplaceAll(text, "\r\n", "\n")))
}

// RunsCommand reports whether text typed into an agent would run a command rather than say something.
func RunsCommand(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && strings.ContainsRune("/!#", rune(text[0]))
}

// submit pastes a message into the input box on screen and sends it.
func submit(ctx context.Context, term terminal, text string) error {
	if err := term.paste(ctx, text); err != nil {
		return err
	}
	// Text and Enter arriving together can read as one paste, which keeps the Enter in it.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(submitPause):
	}
	return term.press(ctx, "enter")
}

// typeClaude types a person's message into an idle Claude Code's input box, where it arrives as they wrote
// it: one sent over its socket gets Claude Code's note that another session sent it. It reports false,
// having typed nothing, when the box cannot be seen empty: someone may be writing there, or a prompt may
// be up, which the Enter would answer.
func typeClaude(ctx context.Context, env *Env, s Session, text string) (bool, error) {
	text = pasted(text)
	if s.Status != StatusIdle || text == "" || RunsCommand(text) {
		return false, nil
	}
	term := emptyBox(ctx, env, s)
	if term == nil {
		return false, nil
	}
	defer term.close()
	return true, submit(ctx, term, text)
}

// emptyBox is s's terminal when its input box is empty, and nil when that cannot be told. Text there may be a
// person's draft or Claude Code's suggestion, which look the same, so neither is typed over.
func emptyBox(ctx context.Context, env *Env, s Session) terminal {
	term, err := terminalOf(ctx, env, s)
	if err != nil {
		return nil
	}
	if screen, err := term.screen(ctx); err == nil && emptyInput.MatchString(lastLines(screen, inputLines)) {
		return term
	}
	term.close()
	return nil
}
