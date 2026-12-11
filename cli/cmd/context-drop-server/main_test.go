package main

import (
	"testing"

	"contextdrop.dev/context-drop/extension"
)

func TestPureServerCompilesNoFirstPartyExtensions(t *testing.T) {
	if got := extension.Registered(); len(got) != 0 {
		t.Fatalf("pure server registered extensions = %v, want none", got)
	}
}
