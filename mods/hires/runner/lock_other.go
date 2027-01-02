//go:build !linux && !darwin

package runner

import "os"

func lockWorkspaceDir(*os.File) bool { return false }
