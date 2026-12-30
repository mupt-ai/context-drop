package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Objects keeps small files the server owns for as long as it wants them, such as photos, under keys
// like "photos/abc.png". Unlike uploaded files they never expire: on GCS a bucket's lifecycle rule must leave
// them alone (scope it to files/ and the legacy drops/ prefix).
type Objects interface {
	PutObject(ctx context.Context, key, contentType string, data []byte) error
	// GetObject returns ErrNotFound when there is no such object.
	GetObject(ctx context.Context, key string) ([]byte, error)
	// DeleteObject succeeds when there is no such object.
	DeleteObject(ctx context.Context, key string) error
}

// ValidObjectKey reports whether a key is a relative path of plain names, with nothing like "..".
func ValidObjectKey(key string) bool {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "\\") {
		return false
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func checkKey(key string) error {
	if !ValidObjectKey(key) {
		return fmt.Errorf("invalid object key %q", key)
	}
	return nil
}

// ———— On disk ————

func (s *LocalStore) objectPath(key string) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}
	return filepath.Join(s.root, filepath.FromSlash(key)), nil
}

func (s *LocalStore) PutObject(ctx context.Context, key, _ string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := s.objectPath(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (s *LocalStore) GetObject(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := s.objectPath(key)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return data, err
}

func (s *LocalStore) DeleteObject(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := s.objectPath(key)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ———— On GCS ————

func (s *GCSStore) objectKey(key string) string {
	if s.prefix == "" {
		return key
	}
	return s.prefix + "/" + key
}

func (s *GCSStore) PutObject(ctx context.Context, key, contentType string, data []byte) error {
	if err := checkKey(key); err != nil {
		return err
	}
	return s.write(ctx, key, contentType, bytes.NewReader(data))
}

// write uploads an object. Cancelling the writer's context abandons the upload, so a failed copy never
// replaces the object.
func (s *GCSStore) write(ctx context.Context, key, contentType string, body io.Reader) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := s.client.Bucket(s.bucket).Object(s.objectKey(key)).NewWriter(ctx)
	w.ContentType = contentType
	if _, err := io.Copy(w, body); err != nil {
		cancel()
		_ = w.Close()
		return err
	}
	return w.Close()
}

func (s *GCSStore) GetObject(ctx context.Context, key string) ([]byte, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	r, err := s.client.Bucket(s.bucket).Object(s.objectKey(key)).NewReader(ctx)
	if isGCSNotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func (s *GCSStore) DeleteObject(ctx context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	err := s.client.Bucket(s.bucket).Object(s.objectKey(key)).Delete(ctx)
	if isGCSNotFound(err) {
		return nil
	}
	return err
}

// ———— In memory ————

// MemoryObjects keeps objects in memory, for tests and previews; they are gone when the process ends.
type MemoryObjects struct {
	mu sync.Mutex
	m  map[string][]byte
}

func NewMemoryObjects() *MemoryObjects { return &MemoryObjects{m: map[string][]byte{}} }

func (o *MemoryObjects) PutObject(_ context.Context, key, _ string, data []byte) error {
	if err := checkKey(key); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.m[key] = bytes.Clone(data)
	return nil
}

func (o *MemoryObjects) GetObject(_ context.Context, key string) ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	d, ok := o.m[key]
	if !ok {
		return nil, ErrNotFound
	}
	return bytes.Clone(d), nil
}

func (o *MemoryObjects) DeleteObject(_ context.Context, key string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.m, key)
	return nil
}

// Keys are the keys of the objects kept, for tests.
func (o *MemoryObjects) Keys() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]string, 0, len(o.m))
	for k := range o.m {
		out = append(out, k)
	}
	return out
}
