package main

import (
	"testing"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

func TestPureServerCompilesNoFirstPartyExtensions(t *testing.T) {
	if got := sdk.Registered(); len(got) != 0 {
		t.Fatalf("pure server registered extensions = %v, want none", got)
	}
}
