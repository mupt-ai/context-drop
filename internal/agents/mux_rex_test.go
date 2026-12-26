package agents

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// A scan of Rex is one rex command however many blocks there are: the daemon scans every couple of
// seconds, and a command for every block was some thirty connections to the Rex server each time.
func TestRexBlocksAreReadInOneCommand(t *testing.T) {
	scan := `{"blocks":[` +
		`{"session_id":"session:s1","session":"calm","block_id":"block:one","label":"shell","window_id":"window:1","child":10,"foreground":11},` +
		`{"session_id":"session:s1","session":"calm","block_id":"block:two","label":"reviewer","window_id":"window:2","child":30,"foreground":31},` +
		`{"session_id":"session:s2","session":"","block_id":"block:three","label":"notes","window_id":"window:3"}]}`
	for _, tc := range []struct {
		name string
		out  string
		err  error
		want string
	}{
		{name: "blocks", out: scan, want: "rex calm/reviewer"},
		{name: "no blocks", out: `{"blocks":{}}`},
		// A server that does not answer is not asked again a block at a time.
		{name: "slow server", err: fmt.Errorf("exit status 1: Error: server status request timed out after 3s")},
		{name: "no server", err: fmt.Errorf("exit status 1: Error: rex server is not running")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHost(t)
			h.vars = map[string]string{"CONTEXT_DROP_REX_BIN": "rex"}
			h.procs[32] = Process{PID: 32, PPID: 31}
			h.respond = func(args []string) ([]byte, error) {
				switch {
				case args[0] != "rex":
					return nil, fmt.Errorf("not running")
				case len(args) > 3 && args[3] == "do":
					return []byte(tc.out), tc.err
				}
				return nil, fmt.Errorf("unexpected %s", strings.Join(args, " "))
			}
			sessions := []Session{{ID: "a", PID: 32}}
			Locate(context.Background(), h.env(), sessions)
			got := ""
			if sessions[0].Location != nil {
				got = sessions[0].Location.String()
			}
			if got != tc.want {
				t.Errorf("located at %q, want %q", got, tc.want)
			}
			var rex [][]string
			for _, cmd := range h.commands {
				if cmd[0] == "rex" {
					rex = append(rex, cmd)
				}
			}
			if len(rex) != 1 || rex[0][1] != "--autostart=false" {
				t.Errorf("rex commands = %q, want one that starts no server", rex)
			}
		})
	}
}
