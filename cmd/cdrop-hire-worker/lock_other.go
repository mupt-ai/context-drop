//go:build !linux && !darwin

package main

import "os"

func lockWorkspaceDir(*os.File) bool { return false }
