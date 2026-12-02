package extensions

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

// CLI is what the context-drop command gives an extension's subcommands.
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
}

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
