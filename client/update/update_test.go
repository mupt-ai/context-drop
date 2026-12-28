package update

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeAndArchiveName(t *testing.T) {
	if v, err := Normalize("0.3.0"); err != nil || v != "v0.3.0" {
		t.Fatalf("Normalize = %q, %v", v, err)
	}
	for _, bad := range []string{"latest", "v1", "../x"} {
		if _, err := Normalize(bad); err == nil {
			t.Errorf("Normalize(%q) accepted", bad)
		}
	}
	if got, _ := ArchiveName("v0.3.0", "darwin", "arm64"); got != "context-drop_0.3.0_macOS_arm64.tar.gz" {
		t.Errorf("darwin arm64 = %s", got)
	}
	if got, _ := ArchiveName("v0.3.0", "linux", "amd64"); got != "context-drop_0.3.0_linux_x86_64.tar.gz" {
		t.Errorf("linux amd64 = %s", got)
	}
	if _, err := ArchiveName("v0.3.0", "windows", "amd64"); err == nil {
		t.Error("windows accepted")
	}
}

func TestLatestReadsRedirect(t *testing.T) {
	serveReleases(t, "v0.4.0", "x", false)
	got, err := Latest(context.Background(), http.DefaultClient)
	if err != nil || got != "v0.4.0" {
		t.Fatalf("Latest = %q, %v", got, err)
	}
}

func TestInstallReplacesBinaryAfterChecksum(t *testing.T) {
	serveReleases(t, "v0.4.0", "NEW-BINARY", false)
	target := filepath.Join(t.TempDir(), "cdrop")
	if err := os.WriteFile(target, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Install(context.Background(), http.DefaultClient, "v0.4.0", target); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(target); string(data) != "NEW-BINARY" {
		t.Fatalf("binary = %q", data)
	}
}

func TestInstallKeepsOldBinaryOnChecksumMismatch(t *testing.T) {
	serveReleases(t, "v0.4.0", "NEW-BINARY", true)
	target := filepath.Join(t.TempDir(), "cdrop")
	os.WriteFile(target, []byte("OLD"), 0o755)
	if err := Install(context.Background(), http.DefaultClient, "v0.4.0", target); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v", err)
	}
	if data, _ := os.ReadFile(target); string(data) != "OLD" {
		t.Fatalf("binary changed to %q", data)
	}
}

// A folder this user cannot write to (a root-owned /usr/local/bin) fails before anything is downloaded
// or changed.
func TestInstallRefusesAFolderItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to any folder")
	}
	releases := serveReleases(t, "v0.4.0", "NEW-BINARY", false)
	dir := t.TempDir()
	target := filepath.Join(dir, "cdrop")
	os.WriteFile(target, []byte("OLD"), 0o755)
	os.Chmod(dir, 0o555)
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if err := Install(context.Background(), http.DefaultClient, "v0.4.0", target); !errors.Is(err, ErrNotWritable) {
		t.Fatalf("err = %v, want ErrNotWritable", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("the folder holds %v", entries)
	}
	if data, _ := os.ReadFile(target); string(data) != "OLD" {
		t.Fatalf("binary changed to %q", data)
	}
	if n := releases.downloads.Load(); n != 0 {
		t.Fatalf("%d downloads before failing", n)
	}
}
