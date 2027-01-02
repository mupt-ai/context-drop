package dispatch

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Lock the stable directory inode, not the checkpoint we replace on every write.
type store struct{ *os.File }

func openStore(path string) (*store, error) {
	// filepath.Join must not clean away a symlink/.. component after locking.
	if filepath.Clean(path) != path {
		return nil, errors.New("use a clean dispatch directory path without trailing slash")
	}
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errors.New("open private dispatch directory failed")
	}
	info, err := dir.Stat()
	if err != nil || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		dir.Close()
		return nil, errors.New("dispatch directory must be owned by this user and mode 0700")
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		dir.Close()
		return nil, errors.New("dispatch directory busy or locking unsupported")
	}
	return &store{dir}, nil
}

type checkpoint struct {
	After      int64  `json:"after"`
	Pending    int64  `json:"pending"`
	Generation string `json:"generation,omitempty"`
	Check      string `json:"check"`
	key        [32]byte
}

// Bind the checksum to this route without recording its addresses, credentials
// or payload. This detects accidents, not malicious edits by the operator.
func (c checkpoint) encode() []byte {
	data := fmt.Appendf(nil, "%x:%d:%d", c.key, c.After, c.Pending)
	// Preserve the original checksum for non-watch routes.
	if c.Generation != "" {
		data = fmt.Appendf(data, ":%s", c.Generation)
	}
	c.Check = fmt.Sprintf("%x", sha256.Sum256(data))
	b, _ := json.Marshal(c)
	return append(b, '\n')
}

func (s *store) load(key [32]byte, init bool, after int64) (checkpoint, error) {
	c := checkpoint{key: key}
	path := filepath.Join(s.Name(), "checkpoint.json")
	info, err := os.Lstat(path)
	if init {
		if !errors.Is(err, os.ErrNotExist) {
			return c, errors.New("cannot initialize: checkpoint already exists or inaccessible")
		}
		c.After = after
		return c, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 512 {
		return c, errors.New("missing or unsafe dispatch checkpoint")
	}
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &c) != nil || c.After < 0 || (c.Pending != 0 && c.Pending <= c.After) || !bytes.Equal(b, c.encode()) {
		return c, errors.New("damaged checkpoint or different dispatch route")
	}
	return c, nil
}

func (s *store) save(c checkpoint) error {
	f, err := os.CreateTemp(s.Name(), ".dispatch-")
	if err != nil {
		return errors.New("cannot create dispatch checkpoint")
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(c.encode()); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil || os.Rename(f.Name(), filepath.Join(s.Name(), "checkpoint.json")) != nil || s.Sync() != nil {
		return errors.New("cannot persist dispatch checkpoint")
	}
	return nil
}
