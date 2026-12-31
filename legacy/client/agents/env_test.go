package agents

import (
	"fmt"
	"testing"
)

func TestParsePSAndLsof(t *testing.T) {
	procs := parsePS([]byte("  40825 32970 ttys012  Tue Nov  3 05:23:28 2026     claude --model x\n" +
		"55276     1 ??       Mon Nov  2 21:20:01 2026     codex app-server --managed-daemon\n"))
	p := procs[40825]
	if p.PPID != 32970 || p.TTY != "/dev/ttys012" || p.Command != "claude --model x" || p.Start.Day() != 3 {
		t.Fatalf("proc = %+v", p)
	}
	if procs[55276].TTY != "" {
		t.Fatalf("daemon tty = %q", procs[55276].TTY)
	}
	files := parseLsof([]byte("p55276\nf39\nn/x/a.lock\np91197\nf12\nn/x/b.lock\nn/x/a.lock\n"))
	if fmt.Sprint(files["/x/a.lock"]) != "[55276 91197]" || fmt.Sprint(files["/x/b.lock"]) != "[91197]" {
		t.Fatalf("lsof = %v", files)
	}
}
