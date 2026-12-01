package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"contextdrop.dev/context-drop/internal/cli"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
	exit    = os.Exit
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		code, say := exitFor(err)
		if say {
			fmt.Fprintln(os.Stderr, err)
		}
		exit(code)
	}
}

// exitFor is the exit status for an error, and whether to print it. A program run in this one's place
// (`context-drop claude`) has said what it had to, and its status is this one's.
func exitFor(err error) (code int, say bool) {
	var status cli.ExitStatus
	if errors.As(err, &status) {
		return int(status), false
	}
	return 1, true
}

func run(args []string, stdout, stderr io.Writer) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := cli.NewRootCommand(cli.BuildInfo{Version: version, Commit: commit, Date: date})
	cmd.SetArgs(cli.ModCallArgs(cmd, args))
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.SetContext(ctx)
	return cli.WithAliasHint(cmd, args, cmd.Execute())
}
