package cli

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/spf13/cobra"
)

// wizardPages are the pages a command asks a person several things with, in the terminal's own scrollback
// and with the look of `cdrop setup`: one question at a time, each left with its answer on the terminal when it closes. A question the person
// leaves (esc, or ctrl+c) returns errCancelled, and the command changes nothing.
type wizardPages interface {
	// Choose asks for one of options, starting on def, and returns its index.
	Choose(title, desc string, options []string, def int) (int, error)
	// Ask asks for a line of text, starting from def; validate, if given, says why a line will not do.
	Ask(title, desc, def string, validate func(string) error) (string, error)
	// Secret is Ask for something not to show, like a key.
	Secret(title, desc string, validate func(string) error) (string, error)
	// Pick asks which of items, starting with the ones on, and returns the same list as it was left.
	Pick(title, desc string, items []string, on []bool) ([]bool, error)
	// Work runs work under a spinner. say puts lines under it, for work that waits on something the
	// person should see, like a link; ctx ends when the person leaves.
	Work(title string, work func(ctx context.Context, say func(lines ...string)) error) error
	// Forget takes answers back off the terminal, by their titles, for questions asked over.
	Forget(titles ...string)
	// Done leaves a line with the answers, a label and what was settled for it, in place of any under the
	// same label: for saying in a few words what several pages came to.
	Done(label, value string)
	// Note leaves a line under the answers once the wizard closes.
	Note(text string)
	// Close gives the terminal back, leaving the answers and the notes.
	Close()
}

// errCancelled is a wizard its person left.
var errCancelled = errors.New("cancelled; nothing was changed")

// wizard is wizardPages on the terminal: the same look and keys as `cdrop setup`.
type wizard struct{ t *tui }

// openHireWizard opens them for a hire command: nil without a terminal to draw on.
func openHireWizard(cmd *cobra.Command) wizardPages {
	if !hasTerminal(cmd) {
		return nil
	}
	return wizard{newTUI(cmd, "A hire")}
}

// left turns setup's own word for a person leaving into the one a command's wizard says.
func left(err error) error {
	if errors.Is(err, errAborted) {
		return errCancelled
	}
	return err
}

func (w wizard) Choose(title, desc string, options []string, def int) (int, error) {
	i, err := w.t.choose(title, desc, options, def)
	return i, left(err)
}

func (w wizard) Ask(title, desc, def string, validate func(string) error) (string, error) {
	v, err := w.t.ask(title, desc, def, validate)
	return v, left(err)
}

func (w wizard) Secret(title, desc string, validate func(string) error) (string, error) {
	v, err := w.t.secret(title, desc, validate)
	return v, left(err)
}

func (w wizard) Pick(title, desc string, items []string, on []bool) ([]bool, error) {
	p := &checkPage{title: title, confirm: "next", leaves: "cancel"}
	if desc != "" {
		p.details = []string{desc}
	}
	for i, label := range items {
		p.items = append(p.items, &checkItem{label: label, checked: i < len(on) && on[i]})
	}
	if w.t.run(p) != navNext {
		return nil, errCancelled
	}
	out := make([]bool, len(items))
	var picked []string
	for i, it := range p.items {
		if out[i] = it.checked; it.checked {
			picked = append(picked, it.label)
		}
	}
	shown := strings.Join(picked, ", ")
	if shown == "" {
		shown = "none"
	}
	w.t.step(title, title, shown)
	return out, nil
}

func (w wizard) Work(title string, work func(ctx context.Context, say func(lines ...string)) error) error {
	var mu sync.Mutex
	var said []string
	say := func(lines ...string) {
		mu.Lock()
		said = lines
		mu.Unlock()
	}
	n, err := w.t.wait(func(frame string, width int) []string {
		mu.Lock()
		details := said
		mu.Unlock()
		return pageHead(title, details, width)
	}, func(ctx context.Context) error { return work(ctx, say) })
	switch {
	case n != navNext:
		return errCancelled
	case err != nil:
		// The command says why, once, under the answers.
		w.t.step(title, "✗ "+title)
	default:
		w.t.step(title, title)
	}
	return err
}

func (w wizard) Forget(titles ...string) {
	for _, title := range titles {
		w.t.unstep(title)
	}
}

func (w wizard) Done(label, value string) {
	w.t.step(label, label, value)
}

func (w wizard) Note(text string) { w.t.note(text) }

func (w wizard) Close() { w.t.close() }
