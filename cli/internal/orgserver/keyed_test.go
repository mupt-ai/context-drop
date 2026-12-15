package orgserver

import (
	"context"
	"contextdrop.dev/context-drop/extensionapi"
	"errors"
	"testing"
)

func TestKeyedStateIsAtomic(t *testing.T) {
	s := testStore(t)
	h := host{s: &Server{store: s}}
	update := func(org string, release, fail bool) error {
		var v struct{ Value any }
		return h.UpdateKeyed(context.Background(), "example", org, "example-app", "id", release, &v, func() error {
			v.Value = "saved"
			if fail {
				v.Value = make(chan int)
			}
			return nil
		})
	}
	if update("lab", false, true) == nil {
		t.Fatal("expected encoding failure")
	}
	if _, held, err := s.KeyOwner("example-app", "id"); held || err != nil {
		t.Fatal("key leaked", err)
	}
	if err := update("lab", false, false); err != nil {
		t.Fatal(err)
	}
	if err := update("another", false, false); !errors.Is(err, extensionapi.ErrTaken) {
		t.Fatal(err)
	}
	if update("lab", true, true) == nil {
		t.Fatal("expected encoding failure")
	}
	if who, _, err := s.KeyOwner("example-app", "id"); who != "lab" || err != nil {
		t.Fatal("key lost", err)
	}
	if err := update("lab", true, false); err != nil {
		t.Fatal(err)
	}
	if err := update("another", false, false); err != nil {
		t.Fatal(err)
	}
}
