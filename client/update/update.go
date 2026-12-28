// Package update installs a published Context Drop release over the running binary.
package update

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// Name is the CLI's name, and its binary's.
const Name = "cdrop"

// Repo is the GitHub repository releases are published from.
const Repo = "mupt-ai/context-drop"

// BaseURL is where releases are served. Tests point it at a local server.
var BaseURL = "https://github.com/" + Repo

var versionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([-+][A-Za-z0-9._+-]+)?$`)

// Normalize returns v with a leading "v", after checking it names a release.
func Normalize(v string) (string, error) {
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if !versionPattern.MatchString(v) {
		return "", fmt.Errorf("%q is not a release version such as v0.3.0", v)
	}
	return v, nil
}

// Latest returns the newest release tag, read from GitHub's latest-release redirect.
func Latest(ctx context.Context, client *http.Client) (string, error) {
	noFollow := *client
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, BaseURL+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode < 300 || resp.StatusCode > 399 || loc == "" {
		return "", fmt.Errorf("could not find the latest release (HTTP %d)", resp.StatusCode)
	}
	return Normalize(filepath.Base(loc))
}

// ArchiveName is the release archive for a version on a platform, as published.
func ArchiveName(version, goos, goarch string) (string, error) {
	osName := map[string]string{"darwin": "macOS", "linux": "linux"}[goos]
	arch := map[string]string{"amd64": "x86_64", "arm64": "arm64"}[goarch]
	if osName == "" || arch == "" {
		return "", fmt.Errorf("no release for %s/%s", goos, goarch)
	}
	return fmt.Sprintf("context-drop_%s_%s_%s.tar.gz", strings.TrimPrefix(version, "v"), osName, arch), nil
}

// Platform reports the archive name for this machine.
func Platform(version string) (string, error) {
	return ArchiveName(version, runtime.GOOS, runtime.GOARCH)
}

// Download fetches url into dest.
func Download(ctx context.Context, client *http.Client, url, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// VerifyChecksum checks file against its line in a sha256sum-style checksums file.
func VerifyChecksum(file, checksums, name string) error {
	list, err := os.ReadFile(checksums)
	if err != nil {
		return err
	}
	var expected string
	for line := range strings.Lines(string(list)) {
		if fields := strings.Fields(line); len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			expected = fields[0]
		}
	}
	if expected == "" {
		return fmt.Errorf("checksum file does not list %s", name)
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), expected) {
		return fmt.Errorf("checksum mismatch for %s", name)
	}
	return nil
}

// ExtractBinary unpacks the cdrop binary from a release archive to dest.
func ExtractBinary(archive, dest string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("release archive does not contain " + Name)
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg || filepath.Base(hdr.Name) != Name {
			continue
		}
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	}
}

// ErrNotWritable is a folder this user cannot write to, so a binary in it cannot be replaced.
var ErrNotWritable = errors.New("not writable")

// Writable checks that this user can add and replace files in dir, by making one there. A folder it
// cannot write to is ErrNotWritable.
func Writable(dir string) error {
	f, err := os.CreateTemp(dir, ".cdrop.check.")
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%s is %w by this user", dir, ErrNotWritable)
	}
	if err != nil {
		return fmt.Errorf("cannot write to %s: %w", dir, err)
	}
	f.Close()
	return os.Remove(f.Name())
}

// Install downloads version, verifies it, and replaces target with it. A folder this user cannot write to
// is ErrNotWritable, found before anything is downloaded or changed.
func Install(ctx context.Context, client *http.Client, version, target string) error {
	return install(ctx, client, version, target, nil)
}

// install is Install that first runs the new binary with verify, when it is not nil: a release that does
// not start on this machine replaces nothing. The new binary is unpacked beside target, where binaries
// run, and renamed over it, so an interrupted update never leaves a partial one.
func install(ctx context.Context, client *http.Client, version, target string, verify func(ctx context.Context, bin, version string) error) error {
	if err := Writable(filepath.Dir(target)); err != nil {
		return err
	}
	staged := filepath.Join(filepath.Dir(target), fmt.Sprintf(".cdrop.new.%d", os.Getpid()))
	defer os.Remove(staged)
	if err := fetch(ctx, client, version, staged); err != nil {
		return err
	}
	if verify != nil {
		if err := verify(ctx, staged, version); err != nil {
			return fmt.Errorf("the new binary did not run: %w", err)
		}
	}
	return os.Rename(staged, target)
}

// fetch downloads version, checks it, and unpacks its binary to dest.
func fetch(ctx context.Context, client *http.Client, version, dest string) error {
	archive, err := Platform(version)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "context-drop-update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	base := BaseURL + "/releases/download/" + version + "/"
	checksums := fmt.Sprintf("context-drop_%s_checksums.txt", strings.TrimPrefix(version, "v"))
	for _, name := range []string{archive, checksums} {
		if err := Download(ctx, client, base+name, filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	if err := VerifyChecksum(filepath.Join(dir, archive), filepath.Join(dir, checksums), archive); err != nil {
		return err
	}
	return ExtractBinary(filepath.Join(dir, archive), dest)
}
