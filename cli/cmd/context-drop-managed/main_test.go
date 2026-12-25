package main

import (
	"slices"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
)

func TestManagedServerCompilesFirstPartyExtensions(t *testing.T) {
	got := extensionapi.Registered()
	for _, want := range []string{"discord", "github", "linear", "slack"} {
		if !slices.ContainsFunc(got, func(d extensionapi.Driver) bool { return d.Name == want }) {
			t.Fatalf("managed server registered extensions = %v, missing %q", got, want)
		}
	}
}
