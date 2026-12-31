package demo

import (
	"contextdrop.dev/context-drop/e2e/internal/harness"
	"testing"
)

func FreshDatabase(t *testing.T) string { return harness.FreshDatabase(t) }
