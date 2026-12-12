package orgserver

import (
	"errors"
	"testing"

	"contextdrop.dev/context-drop/extension"
)

type keyedInstall struct {
	Workspace string
	Value     any
}

func (v *keyedInstall) ExtensionKeys() []string { return []string{v.Workspace} }

func TestExtensionStateAndKeyCommitTogether(t *testing.T) {
	s := testStore(t)
	update := func(org, key string, value any) error {
		var v keyedInstall
		return s.UpdateExtension(t.Context(), "example", org, &v, func() error {
			v = keyedInstall{key, value}
			return nil
		})
	}
	check := func(org, key string) {
		t.Helper()
		var v keyedInstall
		if _, err := s.GetExtension("example", org, &v); err != nil || v.Workspace != key {
			t.Fatalf("state for %s: %+v, %v", org, v, err)
		}
		owner, ok, err := s.KeyOwner("example", key)
		if err != nil || !ok || owner != org {
			t.Fatalf("owner of %s: %q, %v", key, owner, err)
		}
	}
	// Serialization fails after updating the key, forcing the transaction to roll back.
	bad := make(chan int)
	if err := update("first", "one", bad); err == nil {
		t.Fatal("bad state committed")
	}
	if err := update("second", "one", nil); err != nil {
		t.Fatal(err)
	}
	if err := update("first", "two", nil); err != nil {
		t.Fatal(err)
	}
	if err := update("first", "one", nil); !errors.Is(err, extension.ErrTaken) {
		t.Fatalf("claim conflict: %v", err)
	}
	if err := update("second", "", bad); err == nil {
		t.Fatal("bad disconnect committed")
	}
	check("second", "one")
	check("first", "two")
	if err := update("second", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := update("first", "one", nil); err != nil {
		t.Fatal(err)
	}
	check("first", "one")
	if _, ok, err := s.KeyOwner("example", "two"); err != nil || ok {
		t.Fatalf("old key retained: %v", err)
	}
}

func TestKeyedStateAdoptsItsOwnExistingClaim(t *testing.T) {
	s := testStore(t)
	if err := s.ClaimKey("example", "one", "acme"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"one", ""} {
		var v keyedInstall
		if err := s.UpdateExtension(t.Context(), "example", "acme", &v, func() error {
			v.Workspace = key
			return nil
		}); err != nil {
			t.Fatalf("changing workspace to %q: %v", key, err)
		}
	}
	if _, ok, err := s.KeyOwner("example", "one"); err != nil || ok {
		t.Fatalf("claim retained: %v", err)
	}
}

// Two orgs can disconnect and connect the same workspace at the same time.
// Depending on the order, the new org gets the key or a conflict it can retry.
func TestKeyedStateConcurrentReleaseAndClaim(t *testing.T) {
	s := testStore(t)
	change := func(org, key string) error {
		var v keyedInstall
		return s.UpdateExtension(t.Context(), "example", org, &v, func() error {
			v.Workspace = key
			return nil
		})
	}
	if err := change("first", "one"); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() { released <- change("first", "") }()
	err := change("second", "one")
	if releaseErr := <-released; releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if errors.Is(err, extension.ErrTaken) {
		err = change("second", "one")
	}
	if err != nil {
		t.Fatal(err)
	}
	if owner, ok, err := s.KeyOwner("example", "one"); err != nil || !ok || owner != "second" {
		t.Fatalf("owner: %q, %v", owner, err)
	}
}
