package storage

import (
	"context"
	"errors"
	"testing"
)

func TestLocalObjects(t *testing.T) {
	ctx := context.Background()
	s := NewLocal(t.TempDir())
	if err := s.PutObject(ctx, "photos/a.png", "image/png", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetObject(ctx, "photos/a.png"); err != nil || string(got) != "x" {
		t.Fatalf("get = %q %v", got, err)
	}
	if err := s.DeleteObject(ctx, "photos/a.png"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteObject(ctx, "photos/a.png"); err != nil {
		t.Fatalf("deleting twice: %v", err)
	}
	if _, err := s.GetObject(ctx, "photos/a.png"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	for _, bad := range []string{"", "/etc/passwd", "../x", "photos/../../x", "a//b", `a\b`} {
		if err := s.PutObject(ctx, bad, "", nil); err == nil {
			t.Fatalf("key %q was taken", bad)
		}
	}
}
