package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadOrCreateKeyDoesNotOverwriteUnreadableOrEmptyKey(t *testing.T) {
	dir := t.TempDir()

	// Normal create + reload.
	normalPath := filepath.Join(dir, "linear-token.key")
	k1, err := loadOrCreateKey(normalPath)
	if err != nil || k1 == "" {
		t.Fatalf("initial loadOrCreateKey = %q, %v", k1, err)
	}
	k2, err := loadOrCreateKey(normalPath)
	if err != nil || k2 != k1 {
		t.Fatalf("reload loadOrCreateKey = %q, %v; want %q", k2, err, k1)
	}

	// Write-only (unreadable) existing key file: ReadFile fails with EACCES,
	// whereas a naive WriteFile would succeed and destroy the original key.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		unreadable := filepath.Join(dir, "unreadable.key")
		const orig = "original-linear-key\n"
		if err := os.WriteFile(unreadable, []byte(orig), 0o200); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

		if key, err := loadOrCreateKey(unreadable); err == nil {
			t.Fatalf("loadOrCreateKey on unreadable file succeeded with %q; expected error", key)
		}
		if err := os.Chmod(unreadable, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(unreadable)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("unreadable key file was overwritten: got %q, want %q", string(got), orig)
		}
	}

	// Existing empty file must not be silently replaced either.
	emptyPath := filepath.Join(dir, "empty.key")
	if err := os.WriteFile(emptyPath, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if key, err := loadOrCreateKey(emptyPath); err == nil {
		t.Fatalf("loadOrCreateKey on empty file succeeded with %q; expected error", key)
	}
	gotEmpty, err := os.ReadFile(emptyPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(gotEmpty)) != "" {
		t.Fatalf("empty key file was overwritten with %q", string(gotEmpty))
	}
}
