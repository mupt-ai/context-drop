package cli

import (
	"fmt"
	"io"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// errListTooLong refuses a list past agentapi.ListCap.
func errListTooLong(n int) error {
	return fmt.Errorf("%d agents match, more than list prints (%d). Search for the ones you want by name, machine, "+
		"directory, or ID (`cdrop list WORDS...`), or narrow it with --machine, --cwd, or --agent", n, agentapi.ListCap)
}

// sayHidden tells how many agents a list without --all left out.
func sayHidden(w io.Writer, hidden int, what string) {
	if hidden > 0 {
		fmt.Fprintln(w, paintFor(w).dim(fmt.Sprintf("%d more %s %s; --all lists them.", hidden, map[bool]string{true: "is", false: "are"}[hidden == 1], what)))
	}
}
