package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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

// release builds a fake GitHub release: a latest-release redirect, an archive
// holding a binary with the given contents, and a checksums file.
func release(t *testing.T, version, binary string, corrupt bool) *httptest.Server {
	t.Helper()
	archiveName, err := Platform(version)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "cdrop", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg})
	tw.Write([]byte(binary))
	tw.Close()
	gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	recorded := hex.EncodeToString(sum[:])
	if corrupt {
		recorded = strings.Repeat("0", 64)
	}
	checksums := fmt.Sprintf("%s  %s\n", recorded, archiveName)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/"+version, http.StatusFound)
		case "/releases/download/" + version + "/" + archiveName:
			w.Write(buf.Bytes())
		case "/releases/download/" + version + "/context-drop_" + strings.TrimPrefix(version, "v") + "_checksums.txt":
			fmt.Fprint(w, checksums)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := BaseURL
	BaseURL = srv.URL
	t.Cleanup(func() { BaseURL = old })
	return srv
}

func TestLatestReadsRedirect(t *testing.T) {
	release(t, "v0.4.0", "x", false)
	got, err := Latest(context.Background(), http.DefaultClient)
	if err != nil || got != "v0.4.0" {
		t.Fatalf("Latest = %q, %v", got, err)
	}
}

// An install made since cdrop: the binary is cdrop, maybe with a context-drop link the installer left
// beside it. It is replaced where it is, and the link stays a link to it.
func TestInstallReplacesBinaryAfterChecksum(t *testing.T) {
	release(t, "v0.4.0", "NEW-BINARY", false)
	dir := t.TempDir()
	target := filepath.Join(dir, "cdrop")
	if err := os.WriteFile(target, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("cdrop", filepath.Join(dir, "context-drop")); err != nil {
		t.Fatal(err)
	}
	res, err := Install(context.Background(), http.DefaultClient, "v0.4.0", target)
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != target || res.Migrated {
		t.Fatalf("result = %+v, want an update in place", res)
	}
	if data, _ := os.ReadFile(target); string(data) != "NEW-BINARY" {
		t.Fatalf("binary = %q", data)
	}
	if dest, err := os.Readlink(filepath.Join(dir, "context-drop")); err != nil || dest != "cdrop" {
		t.Fatalf("context-drop -> %q (%v), want the link to cdrop", dest, err)
	}
}

func TestInstallKeepsOldBinaryOnChecksumMismatch(t *testing.T) {
	release(t, "v0.4.0", "NEW-BINARY", true)
	target := filepath.Join(t.TempDir(), "cdrop")
	os.WriteFile(target, []byte("OLD"), 0o755)
	if _, err := Install(context.Background(), http.DefaultClient, "v0.4.0", target); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v", err)
	}
	if data, _ := os.ReadFile(target); string(data) != "OLD" {
		t.Fatalf("binary changed to %q", data)
	}
}

// An install from before cdrop is a file named context-drop, perhaps with a cdrop link to it (or to a
// context-drop since moved). The update leaves it as install.sh does: the new binary as cdrop, and
// context-drop a link to it.
func TestInstallGivesAnInstallFromBeforeCdropItsName(t *testing.T) {
	for name, cdrop := range map[string]string{"no cdrop": "", "a cdrop link to it": "context-drop", "a cdrop link to one since moved": "/gone/context-drop"} {
		t.Run(name, func(t *testing.T) {
			release(t, "v0.4.0", "NEW-BINARY", false)
			dir := t.TempDir()
			target := filepath.Join(dir, "context-drop")
			if err := os.WriteFile(target, []byte("OLD"), 0o755); err != nil {
				t.Fatal(err)
			}
			if cdrop != "" {
				if err := os.Symlink(cdrop, filepath.Join(dir, "cdrop")); err != nil {
					t.Fatal(err)
				}
			}
			res, err := Install(context.Background(), http.DefaultClient, "v0.4.0", target)
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(dir, "cdrop"); res.Path != want || !res.Migrated {
				t.Fatalf("result = %+v, want the binary at %s", res, want)
			}
			if info, err := os.Lstat(res.Path); err != nil || !info.Mode().IsRegular() {
				t.Fatalf("cdrop is not a file: %v %v", info, err)
			}
			if data, _ := os.ReadFile(res.Path); string(data) != "NEW-BINARY" {
				t.Fatalf("cdrop = %q", data)
			}
			if dest, err := os.Readlink(target); err != nil || dest != "cdrop" {
				t.Fatalf("context-drop -> %q (%v), want a link to cdrop", dest, err)
			}
			if leftover, _ := filepath.Glob(filepath.Join(dir, ".*")); len(leftover) != 0 {
				t.Fatalf("files left behind: %v", leftover)
			}
		})
	}
}

// When context-drop cannot be made a link, cdrop is put back as it was, so the error is true that nothing
// changed, and the next update does not take the new cdrop for another program but migrates.
func TestInstallRetriesAMigrationWhoseLinkFailed(t *testing.T) {
	for name, cdrop := range map[string]string{"no cdrop": "", "a cdrop link to it": "context-drop"} {
		t.Run(name, func(t *testing.T) {
			release(t, "v0.4.0", "NEW-BINARY", false)
			dir := t.TempDir()
			target := filepath.Join(dir, "context-drop")
			os.WriteFile(target, []byte("OLD"), 0o755)
			if cdrop != "" {
				os.Symlink(cdrop, filepath.Join(dir, "cdrop"))
			}
			// A folder where the link is staged makes the link step fail.
			block := filepath.Join(dir, fmt.Sprintf(".context-drop.link.%d", os.Getpid()))
			os.MkdirAll(filepath.Join(block, "x"), 0o755)
			_, err := Install(context.Background(), http.DefaultClient, "v0.4.0", target)
			if err == nil || !strings.Contains(err.Error(), "put back as they were") {
				t.Fatalf("err = %v, want the link step to fail and be undone", err)
			}
			if data, _ := os.ReadFile(target); string(data) != "OLD" {
				t.Fatalf("context-drop = %q", data)
			}
			if dest, _ := os.Readlink(filepath.Join(dir, "cdrop")); dest != cdrop {
				t.Fatalf("cdrop -> %q, want it as it was (%q)", dest, cdrop)
			}
			if _, err := os.Lstat(filepath.Join(dir, "cdrop")); cdrop == "" && !os.IsNotExist(err) {
				t.Fatalf("cdrop is still there: %v", err)
			}

			os.RemoveAll(block)
			res, err := Install(context.Background(), http.DefaultClient, "v0.4.0", target)
			if err != nil || !res.Migrated {
				t.Fatalf("retry: %+v, %v; want a migration", res, err)
			}
			if dest, err := os.Readlink(target); err != nil || dest != "cdrop" {
				t.Fatalf("retry: context-drop -> %q (%v), want a link to cdrop", dest, err)
			}
		})
	}
}

// A cdrop beside an old install that is some other program is not touched; context-drop is updated where
// it is, and the result says why it kept its name.
func TestInstallLeavesAnotherCdropAlone(t *testing.T) {
	release(t, "v0.4.0", "NEW-BINARY", false)
	dir := t.TempDir()
	target := filepath.Join(dir, "context-drop")
	other := filepath.Join(dir, "cdrop")
	os.WriteFile(target, []byte("OLD"), 0o755)
	os.WriteFile(other, []byte("someone else's"), 0o755)
	res, err := Install(context.Background(), http.DefaultClient, "v0.4.0", target)
	if err != nil {
		t.Fatal(err)
	}
	if res.Migrated || res.Path != target || res.OtherCdrop != other {
		t.Fatalf("result = %+v", res)
	}
	if data, _ := os.ReadFile(target); string(data) != "NEW-BINARY" {
		t.Fatalf("context-drop = %q", data)
	}
	if data, _ := os.ReadFile(other); string(data) != "someone else's" {
		t.Fatalf("the other cdrop became %q", data)
	}
}

// A folder this user cannot write to (a root-owned /usr/local/bin) fails before anything is downloaded
// or changed.
func TestInstallRefusesAFolderItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to any folder")
	}
	srv := release(t, "v0.4.0", "NEW-BINARY", false)
	downloads := 0
	inner := srv.Config.Handler
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { downloads++; inner.ServeHTTP(w, r) })
	for _, name := range []string{"context-drop", "cdrop"} {
		dir := t.TempDir()
		target := filepath.Join(dir, name)
		os.WriteFile(target, []byte("OLD"), 0o755)
		os.Chmod(dir, 0o555)
		t.Cleanup(func() { os.Chmod(dir, 0o755) })
		if _, err := Install(context.Background(), http.DefaultClient, "v0.4.0", target); !errors.Is(err, ErrNotWritable) {
			t.Fatalf("%s: err = %v, want ErrNotWritable", name, err)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 1 {
			t.Fatalf("%s: the folder holds %v", name, entries)
		}
		if data, _ := os.ReadFile(target); string(data) != "OLD" {
			t.Fatalf("%s: binary changed to %q", name, data)
		}
	}
	if downloads != 0 {
		t.Fatalf("%d downloads before failing", downloads)
	}
}
