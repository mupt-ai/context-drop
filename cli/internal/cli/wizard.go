package cli

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/extensions"
)

// wizard is setup's pages for a command of an extension (extensions.Wizard): the same frame, keys and
// checklist as `cdrop setup`.
type wizard struct{ t *tui }

// openWizard is extensions.CLI's Wizard: nil without a terminal to draw on.
func openWizard(cmd *cobra.Command, subtitle string) extensions.Wizard {
	if !hasTerminal(cmd) {
		return nil
	}
	return wizard{newTUI(cmd, subtitle)}
}

// left turns setup's own word for a person leaving into the one extensions know.
func left(err error) error {
	if errors.Is(err, errAborted) {
		return extensions.ErrAborted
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
		return nil, extensions.ErrAborted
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
	w.t.step(title, title+"  "+ansiGray+shown+ansiReset)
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
		return append(pageHead(title, details, width), "", "  "+ansiMint+frame+ansiReset+" "+ansiGray+"working…"+ansiReset)
	}, func(ctx context.Context) error { return work(ctx, say) })
	switch {
	case n != navNext:
		return extensions.ErrAborted
	case err != nil:
		// The command says why, once, under the checklist.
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
	w.t.step(label, label+"  "+ansiGray+value+ansiReset)
}

func (w wizard) Note(text string) { w.t.note(text) }

func (w wizard) Close() { w.t.close() }
