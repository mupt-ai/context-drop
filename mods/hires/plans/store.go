package plans

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxRecord = 512 << 10

type record struct {
	Account
	Owner       string          `json:"owner"`
	Credentials json.RawMessage `json:"credentials"`
}

// New opens a dedicated server-private directory. It rejects existing
// directories with permissions other than 0700, symlinks, and non-32-byte keys.
// Use one Vault per directory in one server process; the operator must retain
// the key across restarts. The executable is a trusted, absolute adapter path.
func New(dir, executable string, key []byte) (*Vault, error) {
	if len(key) != 32 || dir == "" || !filepath.IsAbs(executable) {
		return nil, ErrInvalid
	}
	dir = filepath.Clean(dir)
	info, err := os.Stat(executable)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return nil, ErrUnavailable
	}
	// Do not silently repair a potentially exposed directory.
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, ErrUnavailable
	}
	info, err = os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, ErrUnavailable
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, ErrUnavailable
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		root.Close()
		return nil, ErrUnavailable
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		root.Close()
		return nil, ErrUnavailable
	}
	return &Vault{root: root, executable: executable, aead: aead, attempts: make(map[string]*attempt), locks: make(map[string]*accountLock)}, nil
}

// Close releases the directory handle after all calls have stopped.
func (v *Vault) Close() error {
	if v.root.Close() != nil {
		return ErrUnavailable
	}
	return nil
}

func ownerPrefix(owner string) string {
	hash := sha256.Sum256([]byte(owner))
	return hex.EncodeToString(hash[:]) + "."
}

func fileName(owner, id string) string { return ownerPrefix(owner) + id + ".plan" }

func aad(owner, id string) []byte { return []byte("hires/plans/v1\x00" + owner + "\x00" + id) }

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", ErrUnavailable
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	s := hex.EncodeToString(b[:])
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:], nil
}

func (v *Vault) load(owner, id string) (record, error) {
	v.files.RLock()
	defer v.files.RUnlock()
	var out record
	name := fileName(owner, id)
	info, err := v.root.Lstat(name)
	if os.IsNotExist(err) {
		return out, ErrNotFound
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > maxRecord {
		return out, ErrUnavailable
	}
	file, err := v.root.Open(name)
	if err != nil {
		return out, ErrUnavailable
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return out, ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(file, maxRecord+1))
	n := v.aead.NonceSize()
	if err != nil || len(data) > maxRecord || len(data) < 1+n+v.aead.Overhead() || data[0] != 1 {
		return out, ErrUnavailable
	}
	plaintext, err := v.aead.Open(nil, data[1:1+n], data[1+n:], aad(owner, id))
	if err != nil || json.Unmarshal(plaintext, &out) != nil {
		return record{}, ErrUnavailable
	}
	_, credentialsOK := credentialsExpiry(out.Credentials, out.Provider)
	if out.Owner != owner || out.ID != id || !providerPattern.MatchString(out.Provider) || !plain(out.Label, 128) || !validModels(out.Models) || !credentialsOK {
		return record{}, ErrUnavailable
	}
	if out.Models == nil {
		out.Models = []string{}
	}
	return out, nil
}

func (v *Vault) save(account record) error {
	plaintext, err := json.Marshal(account)
	if err != nil || len(plaintext) > maxRecord-64 {
		return ErrUnavailable
	}
	nonce := make([]byte, v.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return ErrUnavailable
	}
	data := append([]byte{1}, nonce...)
	data = v.aead.Seal(data, nonce, plaintext, aad(account.Owner, account.ID))
	token, err := newID()
	if err != nil {
		return err
	}
	tmp := ".pending-" + token
	file, err := v.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return ErrUnavailable
	}
	defer v.root.Remove(tmp)
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return ErrUnavailable
	}
	v.files.Lock()
	defer v.files.Unlock()
	if err := v.root.Rename(tmp, fileName(account.Owner, account.ID)); err != nil {
		return ErrUnavailable
	}
	return v.syncDirectory()
}

func (v *Vault) syncDirectory() error {
	file, err := v.root.Open(".")
	if err != nil {
		return ErrUnavailable
	}
	defer file.Close()
	if file.Sync() != nil {
		return ErrUnavailable
	}
	return nil
}

func (v *Vault) accountIDs(owner string) ([]string, error) {
	file, err := v.root.Open(".")
	if err != nil {
		return nil, ErrUnavailable
	}
	defer file.Close()
	prefix := ownerPrefix(owner)
	ids := []string{}
	for {
		entries, err := file.ReadDir(128)
		if err != nil && err != io.EOF {
			return nil, ErrUnavailable
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".plan") {
				continue
			}
			id := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".plan")
			if !uuidPattern.MatchString(id) {
				return nil, ErrUnavailable
			}
			ids = append(ids, id)
		}
		if err == io.EOF {
			return ids, nil
		}
	}
}
