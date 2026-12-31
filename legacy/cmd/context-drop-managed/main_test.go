package main

import (
	"slices"
	"testing"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

func TestManagedServerCompilesFirstPartyExtensions(t *testing.T) {
	got := sdk.Registered()
	for _, want := range []string{"github", "linear", "slack"} {
		if !slices.ContainsFunc(got, func(d sdk.Driver) bool { return d.Name == want }) {
			t.Fatalf("managed server registered extensions = %v, missing %q", got, want)
		}
	}
}
