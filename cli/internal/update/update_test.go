package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	tw.WriteHeader(&tar.Header{Name: "context-drop", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg})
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

func TestInstallReplacesBinaryAfterChecksum(t *testing.T) {
	release(t, "v0.4.0", "NEW-BINARY", false)
	target := filepath.Join(t.TempDir(), "context-drop")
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
	release(t, "v0.4.0", "NEW-BINARY", true)
	target := filepath.Join(t.TempDir(), "context-drop")
	os.WriteFile(target, []byte("OLD"), 0o755)
	if err := Install(context.Background(), http.DefaultClient, "v0.4.0", target); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v", err)
	}
	if data, _ := os.ReadFile(target); string(data) != "OLD" {
		t.Fatalf("binary changed to %q", data)
	}
}

func TestLinkShortNameLinksCdropBesideTheBinary(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "context-drop")
	if err := os.WriteFile(bin, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	made, err := LinkShortName(bin)
	if err != nil || !made {
		t.Fatalf("first link: made=%v err=%v", made, err)
	}
	link := filepath.Join(dir, ShortName)
	if dest, err := os.Readlink(link); err != nil || dest != "context-drop" {
		t.Fatalf("link points at %q (%v), want the binary beside it by name", dest, err)
	}
	// A link that already runs this binary is left alone.
	if made, err := LinkShortName(bin); err != nil || made {
		t.Fatalf("second link: made=%v err=%v", made, err)
	}
	// One whose binary is gone is pointed here.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "moved-away", "context-drop"), link); err != nil {
		t.Fatal(err)
	}
	if made, err := LinkShortName(bin); err != nil || !made {
		t.Fatalf("dangling link: made=%v err=%v", made, err)
	}
	if got, err := os.ReadFile(link); err != nil || string(got) != "binary" {
		t.Fatalf("link reads %q (%v)", got, err)
	}
}

func TestLinkShortNameLeavesAnotherProgramAlone(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "context-drop")
	other := filepath.Join(dir, ShortName)
	if err := os.WriteFile(bin, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("someone else's cdrop"), 0o755); err != nil {
		t.Fatal(err)
	}
	made, err := LinkShortName(bin)
	if err == nil || made || !strings.Contains(err.Error(), "another program") {
		t.Fatalf("made=%v err=%v, want an error naming the other program", made, err)
	}
	if got, _ := os.ReadFile(other); string(got) != "someone else's cdrop" {
		t.Fatalf("the other program was changed: %q", got)
	}
}

// A cdrop link that is there and cannot be followed is not known to be stale, so it is not replaced.
func TestLinkShortNameLeavesALinkItCannotRead(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "context-drop")
	if err := os.WriteFile(bin, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Two links that point at each other: following cdrop fails, and not because its target is gone.
	link, other := filepath.Join(dir, ShortName), filepath.Join(dir, "loop")
	if err := os.Symlink("loop", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ShortName, other); err != nil {
		t.Fatal(err)
	}
	made, err := LinkShortName(bin)
	if err == nil || made || !strings.Contains(err.Error(), "was left as it is") {
		t.Fatalf("made=%v err=%v, want the link left alone with the reason", made, err)
	}
	if dest, _ := os.Readlink(link); dest != "loop" {
		t.Fatalf("the link now points at %q", dest)
	}

	// Nor is a link to some other program that is gone.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "gone", "other-tool"), link); err != nil {
		t.Fatal(err)
	}
	if made, err := LinkShortName(bin); err == nil || made {
		t.Fatalf("a dangling link to another program: made=%v err=%v", made, err)
	}
}
