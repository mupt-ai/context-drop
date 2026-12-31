package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/shared/files"
)

func TestLocalStorePutAndGet(t *testing.T) {
	store := NewLocal(t.TempDir())
	meta := files.Metadata{ID: "ABCDEFGHIJKLMNOP", Filename: "hello.txt", ContentType: "text/plain", Size: 5, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	if err := store.Put(context.Background(), meta, bytes.NewBufferString("hello")); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetMeta(context.Background(), meta.ID)
	if err != nil || got.ID != meta.ID || got.Filename != meta.Filename {
		t.Fatalf("GetMeta() = %+v, %v", got, err)
	}
	blob, err := store.GetBlob(context.Background(), got)
	if err != nil {
		t.Fatal(err)
	}
	defer blob.Close()
	data, err := io.ReadAll(blob)
	if err != nil || string(data) != "hello" {
		t.Fatalf("GetBlob() = %q, %v", data, err)
	}
}

func TestLocalStoreErrors(t *testing.T) {
	store := NewLocal(t.TempDir())
	if _, err := store.GetMeta(context.Background(), "bad"); err == nil {
		t.Fatal("GetMeta(invalid) error = nil")
	}
	if _, err := store.GetMeta(context.Background(), "ABCDEFGHIJKLMNOP"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetMeta(missing) = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.Put(ctx, files.Metadata{ID: "ABCDEFGHIJKLMNOP"}, bytes.NewReader(nil)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put(canceled) = %v", err)
	}
}

func TestLocalDeleteExpired(t *testing.T) {
	ctx := context.Background()
	store := NewLocal(t.TempDir())
	now := time.Now().UTC()
	put := func(id string, expires time.Time) {
		t.Helper()
		meta := files.Metadata{ID: id, ExpiresAt: expires}
		if err := store.Put(ctx, meta, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	oldID, liveID := "p.ABCDEFGHIJKLMNOP", "p.QRSTUVWXYZabcdef"
	put(oldID, now.Add(-time.Minute))
	put(liveID, now.Add(time.Hour))
	// Swap the expiries under the legacy prefix to catch reads from the wrong directory.
	for _, legacy := range []struct {
		id      string
		expires time.Time
	}{
		{liveID, now.Add(-time.Minute)}, {oldID, now.Add(time.Hour)},
	} {
		metadata, err := json.Marshal(files.Metadata{ID: legacy.id, PrivateOrg: "lab", ExpiresAt: legacy.expires})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.PutObject(ctx, "drops/"+legacy.id+"/"+files.MetaName, "application/json", metadata); err != nil {
			t.Fatal(err)
		}
		if err := store.PutObject(ctx, "drops/"+legacy.id+"/"+files.BlobName, "text/plain", []byte("x")); err != nil {
			t.Fatal(err)
		}
	}

	n, err := store.DeleteExpired(ctx, now)
	if err != nil || n != 2 {
		t.Fatalf("DeleteExpired = %d, %v; want 2", n, err)
	}
	if _, err := store.GetMeta(ctx, oldID); err != ErrNotFound {
		t.Fatalf("expired file still readable: %v", err)
	}
	if _, err := store.GetMeta(ctx, liveID); err != nil {
		t.Fatalf("live file removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(store.root, "drops", liveID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired legacy upload still exists: %v", err)
	}
	if _, err := store.GetObject(ctx, "drops/"+oldID+"/"+files.BlobName); err != nil {
		t.Fatalf("live legacy upload removed: %v", err)
	}
}

func TestLocalDeleteExpiredRemovesStaleHalfWrittenFiles(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store := NewLocal(root)
	id, _ := files.NewID()
	dir := filepath.Join(root, "files", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, files.BlobName), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.DeleteExpired(ctx, time.Now()); n != 0 {
		t.Fatal("removed a file that may still be uploading")
	}
	if n, err := store.DeleteExpired(ctx, time.Now().Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("DeleteExpired = %d, %v; want the stale half-written file removed", n, err)
	}
}
