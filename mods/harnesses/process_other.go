//go:build !unix

package harnesses

import "os/exec"

func prepare(cmd *exec.Cmd)   {}
func terminate(cmd *exec.Cmd) { _ = cmd.Process.Kill() }
