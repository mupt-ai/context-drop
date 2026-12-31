package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// openBrowser opens a link in the person's default browser. The caller prints the link as well. Tests
// replace it, so that nothing opens a real one.
var openBrowser = func(link string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	return exec.Command(name, link).Start()
}

// showLink prints a link and, when open is set, opens it in the browser too.
func showLink(cmd *cobra.Command, link string, open bool) {
	fmt.Fprintln(cmd.OutOrStdout(), link)
	if !open {
		return
	}
	if err := openBrowser(link); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Open the link above yourself: %v\n", err)
	}
}

// stdinIsTerminal reports whether cmd reads from a terminal.
func stdinIsTerminal(cmd *cobra.Command) bool {
	f, ok := cmd.InOrStdin().(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// readSecret prompts for a line and reads it from in, without echoing it when stdin is a terminal.
func readSecret(cmd *cobra.Command, in *bufio.Reader, prompt string) (string, error) {
	fmt.Fprint(cmd.ErrOrStderr(), prompt)
	if stdinIsTerminal(cmd) {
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
