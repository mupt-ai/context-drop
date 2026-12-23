package main

import (
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
)

func TestPureServerCompilesNoFirstPartyExtensions(t *testing.T) {
	if got := extensionapi.Registered(); len(got) != 0 {
		t.Fatalf("pure server registered extensions = %v, want none", got)
	}
}
