// Package update installs a published Context Drop release over the running binary.
package update

import (
	"archive/tar"
	"bufio"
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
	list, err := os.Open(checksums)
	if err != nil {
		return err
	}
	defer list.Close()
	var expected string
	scanner := bufio.NewScanner(list)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && strings.TrimPrefix(fields[len(fields)-1], "*") == name {
			expected = fields[0]
			break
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

// ExtractBinary unpacks the cdrop binary from a release archive into dir.
func ExtractBinary(archive, dir string) (string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return "", errors.New("release archive does not contain cdrop")
		}
		if err != nil {
			return "", err
		}
		if hdr.Typeflag != tar.TypeReg || filepath.Base(hdr.Name) != "cdrop" {
			continue
		}
		out := filepath.Join(dir, "context-drop.extracted")
		o, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return "", err
		}
		if _, err := io.Copy(o, tr); err != nil {
			o.Close()
			return "", err
		}
		return out, o.Close()
	}
}

// LegacyName is what the CLI was called before cdrop. An install from then may still have a file or
// link by that name beside the binary.
const LegacyName = "context-drop"

// Name is the CLI's name.
const Name = "cdrop"

// ErrOtherCdrop is a cdrop beside an old install that is some other program.
var ErrOtherCdrop = errors.New("another program")

// ErrNotWritable is a folder this user cannot write to, so a binary in it cannot be replaced.
var ErrNotWritable = errors.New("not writable")

// Migration moves an install from before cdrop, a file named context-drop, to the end state install.sh
// leaves: the binary as cdrop in the same folder, and context-drop a link to it.
type Migration struct {
	Legacy string // the context-drop file
	Cdrop  string // where cdrop goes, beside it
}

// NeedsMigration reports the migration for the binary at target, a path with no links left in it: there
// is one when it is a file named context-drop. A cdrop beside it that is some other program is not
// replaced: that is ErrOtherCdrop, returned with the migration it would have been.
func NeedsMigration(target string) (Migration, bool, error) {
	info, err := os.Lstat(target)
	if filepath.Base(target) != LegacyName || err != nil || !info.Mode().IsRegular() {
		return Migration{}, false, nil
	}
	m := Migration{Legacy: target, Cdrop: filepath.Join(filepath.Dir(target), Name)}
	if _, err := os.Lstat(m.Cdrop); errors.Is(err, os.ErrNotExist) {
		return m, true, nil
	} else if err != nil {
		return m, false, err
	}
	// cdrop is ours when it runs this binary (the link that update and the installer added before cdrop
	// was the only name), or when it is a link to a context-drop that is gone (from an install since moved).
	if there, err := os.Stat(m.Cdrop); err == nil && os.SameFile(info, there) {
		return m, true, nil
	} else if errors.Is(err, os.ErrNotExist) {
		if dest, err := os.Readlink(m.Cdrop); err == nil && filepath.Base(dest) == LegacyName {
			return m, true, nil
		}
	}
	return m, false, fmt.Errorf("%s is %w, so it was left as it is", m.Cdrop, ErrOtherCdrop)
}

// Run puts bin at m.Cdrop and then makes m.Legacy a link to it, each by a rename, so context-drop is a
// whole binary at every moment. When the link cannot be made, cdrop is put back as it was, so both are
// as they were and the next try migrates again. bin may be m.Legacy itself.
func (m Migration) Run(bin string) error {
	dir := filepath.Dir(m.Legacy)
	staged := filepath.Join(dir, fmt.Sprintf(".cdrop.new.%d", os.Getpid()))
	if err := copyFile(bin, staged); err != nil {
		os.Remove(staged)
		return fmt.Errorf("cannot write next to %s: %w", m.Legacy, err)
	}
	// What cdrop was (nothing, or a link to context-drop), to put back: a cdrop file left beside a
	// context-drop file would look like another program to the next try.
	was, _ := os.Readlink(m.Cdrop)
	if err := os.Rename(staged, m.Cdrop); err != nil {
		os.Remove(staged)
		return fmt.Errorf("cannot write %s: %w", m.Cdrop, err)
	}
	err := linkAs(Name, m.Legacy)
	if err == nil {
		return nil
	}
	undo := os.Remove(m.Cdrop)
	if was != "" {
		undo = linkAs(was, m.Cdrop)
	}
	if undo != nil {
		return fmt.Errorf("%s could not be made a link to %s (%w), and the new %s could not be taken out again (%v): remove it and update again", m.Legacy, m.Cdrop, err, m.Cdrop, undo)
	}
	return fmt.Errorf("%s could not be made a link to %s, so both were put back as they were: %w", m.Legacy, m.Cdrop, err)
}

// linkAs makes path a symbolic link to dest, replacing what is there by a rename.
func linkAs(dest, path string) error {
	link := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.link.%d", filepath.Base(path), os.Getpid()))
	os.Remove(link)
	err := os.Symlink(dest, link)
	if err == nil {
		err = os.Rename(link, path)
	}
	if err != nil {
		os.Remove(link)
	}
	return err
}

// Migrate migrates the binary at exe, a path with no links left in it, onto itself when it is an install
// from before cdrop: a copy of it becomes cdrop, and exe a link to that. It reports whether it did. It
// changes nothing when a cdrop beside exe is another program (ErrOtherCdrop) or the folder is not
// writable (ErrNotWritable).
func Migrate(exe string) (Migration, bool, error) {
	m, need, err := NeedsMigration(exe)
	if !need || err != nil {
		return m, false, err
	}
	if err := Writable(filepath.Dir(exe)); err != nil {
		return m, false, err
	}
	if err := m.Run(exe); err != nil {
		return m, false, err
	}
	return m, true, nil
}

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

// Replace swaps the file at target for newBin. The new file is written beside
// target and renamed over it, so an interrupted update never leaves a partial binary.
func Replace(newBin, target string) error {
	staged := filepath.Join(filepath.Dir(target), fmt.Sprintf(".context-drop.new.%d", os.Getpid()))
	if err := copyFile(newBin, staged); err != nil {
		return fmt.Errorf("cannot write next to %s: %w", target, err)
	}
	if err := os.Rename(staged, target); err != nil {
		os.Remove(staged)
		return fmt.Errorf("cannot replace %s: %w", target, err)
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Result is what Install did.
type Result struct {
	Path       string // the binary installed: target, or cdrop beside it when target was context-drop
	Migrated   bool   // target was a context-drop file, and is now a link to Path
	OtherCdrop string // a cdrop beside a context-drop target that is another program, left as it is
}

// Install downloads version, verifies it, and replaces target with it. A target that is an install from
// before cdrop is migrated instead (see Migration), unless a cdrop beside it is another program. A folder
// this user cannot write to is ErrNotWritable, found before anything is downloaded or changed.
func Install(ctx context.Context, client *http.Client, version, target string) (Result, error) {
	return install(ctx, client, version, target, nil)
}

// install is Install that first runs the new binary with verify, when it is not nil, staged beside
// target: a release that does not start on this machine replaces nothing.
func install(ctx context.Context, client *http.Client, version, target string, verify func(ctx context.Context, bin, version string) error) (Result, error) {
	res := Result{Path: target}
	m, migrate, err := NeedsMigration(target)
	if errors.Is(err, ErrOtherCdrop) {
		res.OtherCdrop = m.Cdrop
	} else if err != nil {
		return res, err
	}
	if err := Writable(filepath.Dir(target)); err != nil {
		return res, err
	}
	dir, err := os.MkdirTemp("", "context-drop-update-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(dir)
	bin, err := fetch(ctx, client, version, dir)
	if err != nil {
		return res, err
	}
	if verify != nil {
		// Beside target, where binaries run, unlike a temporary folder that may be mounted noexec.
		staged := filepath.Join(filepath.Dir(target), fmt.Sprintf(".cdrop.verify.%d", os.Getpid()))
		defer os.Remove(staged)
		if err := copyFile(bin, staged); err != nil {
			return res, fmt.Errorf("cannot write next to %s: %w", target, err)
		}
		if err := verify(ctx, staged, version); err != nil {
			return res, fmt.Errorf("the new binary did not run: %w", err)
		}
		bin = staged
	}
	if !migrate {
		return res, Replace(bin, target)
	}
	if err := m.Run(bin); err != nil {
		return res, err
	}
	res.Path, res.Migrated = m.Cdrop, true
	return res, nil
}

// fetch downloads version into dir, verifies it, and unpacks its binary there.
func fetch(ctx context.Context, client *http.Client, version, dir string) (string, error) {
	archive, err := Platform(version)
	if err != nil {
		return "", err
	}
	base := BaseURL + "/releases/download/" + version
	checksums := fmt.Sprintf("context-drop_%s_checksums.txt", strings.TrimPrefix(version, "v"))
	archivePath := filepath.Join(dir, archive)
	checksumPath := filepath.Join(dir, checksums)
	if err := Download(ctx, client, base+"/"+archive, archivePath); err != nil {
		return "", err
	}
	if err := Download(ctx, client, base+"/"+checksums, checksumPath); err != nil {
		return "", err
	}
	if err := VerifyChecksum(archivePath, checksumPath, archive); err != nil {
		return "", err
	}
	return ExtractBinary(archivePath, dir)
}
