// Package workerkey handles the private handoff between the owner and worker.
package workerkey

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var valid = regexp.MustCompile(`^cda_[a-zA-Z0-9_-]{43}$`)
var invalid = errors.New("expected a private regular file containing one worker key")

func Read(path string) (string, error) {
	// An atomic rename between Lstat and Open changes the inode.
	token, err := readOnce(path)
	if err != nil {
		return readOnce(path)
	}
	return token, nil
}

func readOnce(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", invalid
	}
	f, err := os.Open(path)
	if err != nil {
		return "", invalid
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) || actual.Mode().Perm()&0077 != 0 {
		return "", invalid
	}
	b, err := io.ReadAll(io.LimitReader(f, 49))
	token := strings.TrimSuffix(string(b), "\n")
	if err != nil || !valid.MatchString(token) {
		return "", invalid
	}
	return token, nil
}

func Replace(path, token string) error {
	if !valid.MatchString(token) {
		return invalid
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".worker-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(token + "\n")
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
