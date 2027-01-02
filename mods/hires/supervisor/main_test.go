package supervisor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/hires/internal/workerkey"
	"contextdrop.dev/context-drop/sdk"
)

func TestInterruptedRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	old, next := "cda_"+strings.Repeat("a", 43), "cda_"+strings.Repeat("b", 43)
	if err := workerkey.Replace(path, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := workerkey.Read(path); err == nil {
		t.Fatal("accepted public file")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("missing supervisor")
		}
		cancel()
		fmt.Fprintf(w, `{"op":"result","result":%q}`, next)
	}))
	defer s.Close()
	owner, _ := sdk.New(s.URL, "synthetic")
	if err := Supervise(ctx, owner, "hire", path); err != nil {
		t.Fatal(err)
	}
	if got, err := workerkey.Read(path); err != nil || got != next {
		t.Fatal("lost rotation", err)
	}
	if err := workerkey.Replace(path, "invalid"); err == nil {
		t.Fatal("invalid replacement")
	}
	if got, err := workerkey.Read(path); err != nil || got != next {
		t.Fatal("interruption destroyed key")
	}
}
