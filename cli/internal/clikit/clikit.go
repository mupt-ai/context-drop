// Package clikit provides shared CLI helpers (org client wiring, terminal prompts,
// browser links, and interactive wizard interface) used by cdrop commands.
package clikit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"contextdrop.dev/context-drop/internal/pool"
)

// CLI is what the cdrop command gives subcommand packages.
type CLI struct {
	// Org is this machine's org membership, or an error saying how to join one.
	Org func() (pool.Membership, error)
	// Server is the org server this machine uses, for printing setup that names it.
	Server func() string
	// Agent is the calling agent's session on this machine, if an agent runs the command.
	Agent func(context.Context) string
	// JSON writes v as indented JSON.
	JSON func(io.Writer, any) error
	// AskOwner tells whoever runs cmd that an owner has to approve a change, and where.
	AskOwner func(cmd *cobra.Command) func(why string, a pool.Approval)
	// Wizard opens the pages a command asks a person several things with, under subtitle. It is nil, or
	// returns nil, where there is no terminal to draw them on: the command then takes flags.
	Wizard func(cmd *cobra.Command, subtitle string) Wizard
	// LetStart adds who, as a machine's list of who may start agents on it names them (pool.StartMachine),
	// to this machine's list, or with on false takes it out, and restarts the daemon with it. It reports
	// whether the list changed. Starters is that list, and whether this machine has a daemon installed
	// whose list LetStart can change.
	LetStart func(who string, on bool) (changed bool, err error)
	Starters func() (who []string, installed bool)
	// StartFolders are the folders who, a persistent agent, may start agents in on this machine as its
	// owner named them, and the folders the machine shares, which it starts them in when none were named.
	// SetStartFolders names them; none forgets them.
	StartFolders    func(who string) (named, shared []string)
	SetStartFolders func(who string, dirs []string) error
	// StartArgs reports whether who, a persistent agent, may give the agents it starts on this machine
	// arguments of their own; SetStartArgs says so, or with on false takes it back.
	StartArgs    func(who string) bool
	SetStartArgs func(who string, on bool) error
}

// Wizard is the pages `cdrop setup` asks its questions with, in the terminal's own scrollback: one
// question at a time, each left with its answer on the terminal when it closes. A question the person
// leaves (esc, or ctrl+c) returns ErrAborted, and the command changes nothing.
type Wizard interface {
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

// ErrAborted is a wizard its person left.
var ErrAborted = errors.New("cancelled; nothing was changed")

// Client is the org client for this machine, for a command.
func (c CLI) Client(cmd *cobra.Command) (pool.Client, pool.Membership, error) {
	m, err := c.Org()
	client := pool.Client{Membership: m}
	if c.AskOwner != nil {
		client.AskOwner = c.AskOwner(cmd)
	}
	return client, m, err
}

// OpenBrowser opens a link in the person's default browser. The caller prints the link as well.
func OpenBrowser(link string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	return exec.Command(name, link).Start()
}

// ShowLink prints a link and, when open is set, opens it in the browser too.
func ShowLink(cmd *cobra.Command, link string, open bool) {
	fmt.Fprintln(cmd.OutOrStdout(), link)
	if !open {
		return
	}
	if err := OpenBrowser(link); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Open the link above yourself: %v\n", err)
	}
}

// StdinIsTerminal reports whether cmd reads from a terminal.
func StdinIsTerminal(cmd *cobra.Command) bool {
	f, ok := cmd.InOrStdin().(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// ReadSecret prompts for a line and reads it from in, without echoing it when stdin is a terminal.
func ReadSecret(cmd *cobra.Command, in *bufio.Reader, prompt string) (string, error) {
	fmt.Fprint(cmd.ErrOrStderr(), prompt)
	if StdinIsTerminal(cmd) {
		b, err := term.ReadPassword(int(cmd.InOrStdin().(*os.File).Fd()))
		fmt.Fprintln(cmd.ErrOrStderr())
		return strings.TrimSpace(string(b)), err
	}
	s, err := in.ReadString('\n')
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return strings.TrimSpace(s), err
}
